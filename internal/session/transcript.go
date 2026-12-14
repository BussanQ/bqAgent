package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"

	"bqagent/internal/privatefile"
)

func (session *Session) ID() string {
	return session.meta.ID
}

func (session *Session) Meta() Meta {
	return session.meta
}

func (session *Session) Dir() string {
	return session.dir
}

func (session *Session) MessagesPath() string {
	return filepath.Join(session.ContextDir(), "messages.jsonl")
}

func (session *Session) OutputPath() string {
	return filepath.Join(session.Dir(), "output.log")
}

func (session *Session) CheckpointPath() string {
	return filepath.Join(session.ContextDir(), "context_checkpoint.json")
}

// WorkingMessagesPath is the full-mode snapshot and the legacy compact path.
// Compact sessions now persist both the journal and working context in MessagesPath.
func (session *Session) WorkingMessagesPath() string {
	return filepath.Join(session.ContextDir(), "working_messages.jsonl")
}

func (session *Session) TranscriptMode() TranscriptMode {
	return session.meta.TranscriptMode
}

func (session *Session) LoadMessages() ([]map[string]any, error) {
	path := session.MessagesPath()
	mu := jsonlMutex(path)
	mu.Lock()
	defer mu.Unlock()
	return readMessagesWithOffsets(path, nil, false)
}

func (session *Session) LoadWorkingMessages() ([]map[string]any, error) {
	if session.TranscriptMode() == TranscriptModeCompact {
		messages, _, err := session.LoadResumableMessages()
		return messages, err
	}
	return session.loadSeparateWorkingMessages()
}

func (session *Session) loadSeparateWorkingMessages() ([]map[string]any, error) {
	if _, err := os.Stat(session.WorkingMessagesPath()); err != nil {
		return nil, err
	}
	return readMessagesJSONL(session.WorkingMessagesPath())
}

// LoadTranscriptProvenance returns the SHA-256 and byte size of the raw
// messages.jsonl file. A missing transcript is represented as an empty file;
// this allows a checkpoint made before the first message to be identified too.
func (session *Session) LoadTranscriptProvenance() (TranscriptProvenance, error) {
	h := sha256.New()
	var provenance TranscriptProvenance
	file, err := os.Open(session.MessagesPath())
	if err == nil {
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return provenance, err
		}
		provenance.ModTime = info.ModTime()
		provenance.Size, err = io.Copy(h, file)
		if err != nil {
			return provenance, err
		}
		if provenance.Size != info.Size() {
			return provenance, ErrContextBusy
		}
	} else if !os.IsNotExist(err) {
		return provenance, err
	}
	provenance.SHA256 = hex.EncodeToString(h.Sum(nil))
	return provenance, nil
}

// LoadResumableMessages may repair a damaged tail and migrate a known
// compact pair. Callers resuming a shared session must own its writer lease.
func (session *Session) LoadResumableMessages() ([]map[string]any, bool, error) {
	messages, usingWorking, err := session.loadResumableMessages()
	if err != nil || session.TranscriptMode() != TranscriptModeCompact {
		return messages, usingWorking, err
	}
	if _, err := os.Stat(session.WorkingMessagesPath()); os.IsNotExist(err) {
		return messages, usingWorking, nil
	} else if err != nil {
		return nil, usingWorking, err
	}
	// Persist the selected legacy snapshot before removing it. If the journal
	// was newer, keep its bytes and checkpoint provenance unchanged.
	if usingWorking {
		if err := writeMessagesJSONL(session.MessagesPath(), messages); err != nil {
			return nil, usingWorking, err
		}
	}
	if err := session.removeSeparateWorkingMessages(); err != nil {
		return nil, usingWorking, err
	}
	return messages, usingWorking, nil
}

func (session *Session) loadResumableMessages() ([]map[string]any, bool, error) {
	workingInfo, workingErr := os.Stat(session.WorkingMessagesPath())
	messageInfo, messageErr := os.Stat(session.MessagesPath())
	if workingErr == nil && (messageErr != nil || !messageInfo.ModTime().After(workingInfo.ModTime())) {
		messages, err := session.loadSeparateWorkingMessages()
		if err == nil {
			return messages, true, nil
		}
		if messageErr == nil {
			fallback, fallbackErr := readMessagesJSONL(session.MessagesPath())
			if fallbackErr == nil {
				return fallback, false, nil
			}
			return nil, false, errors.Join(err, fallbackErr)
		}
		return nil, true, err
	}
	if messageErr == nil {
		messages, err := readMessagesJSONL(session.MessagesPath())
		if err == nil {
			return messages, false, nil
		}
		// A damaged journal must not silently roll back to an older snapshot.
		// Only an incomplete final record is repaired by the JSONL reader.
		return nil, false, err
	}
	if workingErr == nil {
		messages, err := session.loadSeparateWorkingMessages()
		return messages, true, err
	}
	if !os.IsNotExist(messageErr) {
		return nil, false, messageErr
	}
	if !os.IsNotExist(workingErr) {
		return nil, false, workingErr
	}
	return nil, false, nil
}

func (session *Session) SaveWorkingMessages(messages []map[string]any) error {
	if err := privatefile.MkdirAll(session.Dir()); err != nil {
		return err
	}
	if session.TranscriptMode() == TranscriptModeCompact {
		if err := writeMessagesJSONL(session.MessagesPath(), messages); err != nil {
			return err
		}
		return session.removeSeparateWorkingMessages()
	}
	return writeMessagesJSONL(session.WorkingMessagesPath(), messages)
}

func (session *Session) SaveWorkingContext(messages []map[string]any) error {
	return session.SaveWorkingMessages(messages)
}

func (session *Session) removeSeparateWorkingMessages() error {
	if err := os.Remove(session.WorkingMessagesPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (session *Session) RecordMessage(message map[string]any) error {
	return session.RecordMessages(message)
}

func (session *Session) RecordMessages(messages ...map[string]any) error {
	if err := privatefile.MkdirAll(session.Dir()); err != nil {
		return err
	}

	entries := make([]any, 0, len(messages))
	for _, message := range messages {
		entries = append(entries, message)
	}
	return appendJSONL(session.MessagesPath(), entries...)
}

func (session *Session) RewriteMessages(messages []map[string]any) error {
	if err := privatefile.MkdirAll(session.Dir()); err != nil {
		return err
	}
	return writeMessagesJSONL(session.MessagesPath(), messages)
}

// RecordCandidate stores audit-only rows in full mode. Records.Add excludes
// them from both conversation history and resumable model input.
func (session *Session) RecordCandidate(row map[string]any) error {
	if session.TranscriptMode() != TranscriptModeFull {
		return nil
	}
	return session.RecordMessage(row)
}
