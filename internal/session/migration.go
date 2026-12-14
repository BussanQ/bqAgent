package session

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"bqagent/internal/privatefile"
)

// Keep immutable content-addressed copies of both inputs. Publishing the
// receipt before replacing messages makes an interrupted conversion reversible.
type transcriptBackup struct {
	SessionID string `json:"session_id"`
	Context   int    `json:"context"`
	Journal   string `json:"journal_sha256"`
	Working   string `json:"working_sha256"`
}

func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyVerified(source, target, digest string) error {
	return privatefile.WriteFunc(target, func(w io.Writer) error {
		input, err := os.Open(source)
		if err != nil {
			return err
		}
		defer input.Close()
		h := sha256.New()
		if _, err := io.Copy(io.MultiWriter(w, h), input); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != digest {
			return errors.New("transcript digest mismatch")
		}
		return nil
	})
}

// CompactSession is an explicit, offline operation. No startup or maintenance
// path downgrades the mode of a full session.
func (store *Store) CompactSession(id string) (string, error) {
	s, release, err := store.OpenForWrite(id)
	if err != nil {
		return "", err
	}
	defer release()
	if s.meta.Status == StatusRunning {
		return "", ErrContextBusy
	}
	if s.TranscriptMode() == TranscriptModeCompact {
		// Retry after the mode switch without ever replacing the original receipt.
		dir, b, err := s.verifiedBackup()
		if err != nil {
			return "", fmt.Errorf("session is not in full mode: %w", err)
		}
		return dir, s.finishCompaction(dir, b)
	}
	journal, working := s.MessagesPath(), s.WorkingMessagesPath()
	// Older builds replaced the journal before switching mode. The separate
	// snapshot can already be older or absent. Verify both backups and any
	// surviving snapshot before applying the normal freshness checks.
	if _, old, err := s.backupReceipt(); err == nil && old.Journal != old.Working {
		digest, err := fileDigest(journal)
		if err != nil {
			return "", err
		}
		if digest == old.Working {
			dir, verified, err := s.verifiedBackup()
			if err != nil {
				// A changed snapshot or damaged backup must not silently
				// replace the receipt for the original full journal.
				return "", err
			}
			return dir, s.publishCompaction(dir, verified)
		}
	}
	raw, err := os.Stat(journal)
	if err != nil {
		return "", err
	}
	snap, err := os.Stat(working)
	if err != nil {
		return "", err
	}
	if raw.ModTime().After(snap.ModTime()) || snap.Size() == 0 {
		return "", errors.New("a current nonempty working snapshot is required")
	}
	// Validate without invoking incomplete-tail recovery on either source.
	for _, path := range []string{journal, working} {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		reader := bufio.NewReader(f)
		for {
			line, readErr := reader.ReadBytes('\n')
			if len(line) > 0 {
				var row map[string]any
				err = json.Unmarshal(line, &row)
				if err == nil && row["role"] == nil {
					err = errors.New("missing transcript role")
				}
				if err != nil {
					break
				}
			}
			if readErr != nil {
				if readErr != io.EOF {
					err = readErr
				}
				break
			}
		}
		f.Close()
		if err != nil {
			return "", fmt.Errorf("invalid %s: %w", path, err)
		}
	}
	b := transcriptBackup{SessionID: s.ID(), Context: s.ContextNumber()}
	if b.Journal, err = fileDigest(journal); err != nil {
		return "", err
	}
	if b.Working, err = fileDigest(working); err != nil {
		return "", err
	}
	dir := filepath.Join(s.ContextDir(), "full-backup")
	for _, file := range []struct{ path, digest string }{{journal, b.Journal}, {working, b.Working}} {
		target := filepath.Join(dir, file.digest+".jsonl")
		if err := copyVerified(file.path, target, file.digest); err != nil {
			return "", err
		}
		if got, err := fileDigest(target); err != nil || got != file.digest {
			return "", errors.New("backup verification failed")
		}
	}
	manifest, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return "", err
	}
	if err = privatefile.WriteFile(filepath.Join(dir, "manifest.json"), manifest); err != nil {
		return "", err
	}
	return dir, s.publishCompaction(dir, b)
}

func (s *Session) publishCompaction(dir string, b transcriptBackup) error {
	// Compact readers already understand a full journal plus working snapshot.
	s.meta.TranscriptMode = TranscriptModeCompact
	if err := s.persistMeta(); err != nil {
		return err
	}
	return s.finishCompaction(dir, b)
}

func (s *Session) finishCompaction(dir string, b transcriptBackup) error {
	if err := copyVerified(filepath.Join(dir, b.Working+".jsonl"), s.MessagesPath(), b.Working); err != nil {
		return err
	}
	return s.removeSeparateWorkingMessages()
}

func (store *Store) RestoreFullSession(id string) error {
	s, release, err := store.OpenForWrite(id)
	if err != nil {
		return err
	}
	defer release()
	if s.meta.Status == StatusRunning {
		return ErrContextBusy
	}
	dir, b, err := s.verifiedBackup()
	if err != nil {
		return err
	}
	if err = copyVerified(filepath.Join(dir, b.Journal+".jsonl"), s.MessagesPath(), b.Journal); err != nil {
		return err
	}
	if err = copyVerified(filepath.Join(dir, b.Working+".jsonl"), s.WorkingMessagesPath(), b.Working); err != nil {
		return err
	}
	s.meta.TranscriptMode = TranscriptModeFull
	return s.persistMeta()
}

func (s *Session) backupReceipt() (string, transcriptBackup, error) {
	var b transcriptBackup
	dir := filepath.Join(s.ContextDir(), "full-backup")
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return "", b, err
	}

	if err = json.Unmarshal(data, &b); err != nil {
		return "", b, err
	}
	if s.ID() != b.SessionID || s.ContextNumber() != b.Context {
		return "", b, errors.New("backup belongs to another session or context")
	}
	return dir, b, nil
}

func (s *Session) verifiedBackup() (string, transcriptBackup, error) {
	dir, b, err := s.backupReceipt()
	if err != nil {
		return "", b, err
	}
	for _, digest := range []string{b.Journal, b.Working} {
		if decoded, err := hex.DecodeString(digest); err != nil || len(decoded) != sha256.Size {
			return "", b, errors.New("invalid backup digest")
		}
		if got, err := fileDigest(filepath.Join(dir, digest+".jsonl")); err != nil || got != digest {
			return "", b, errors.New("backup verification failed")
		}
	}
	// Accept either side of an interrupted migration, never a later conversation.
	raw, err := fileDigest(s.MessagesPath())
	if err != nil {
		return "", b, err
	}
	if raw != b.Working && raw != b.Journal {
		return "", b, errors.New("transcript changed after backup; restore would discard newer messages")
	}
	snap, err := fileDigest(s.WorkingMessagesPath())
	if err != nil && !os.IsNotExist(err) {
		return "", b, err
	}
	if err == nil && snap != b.Working {
		return "", b, errors.New("working snapshot changed after backup")
	}
	return dir, b, nil
}
