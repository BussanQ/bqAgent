package session

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"bqagent/internal/safepath"
)

type Store struct {
	workspaceRoot string
	agentDir      string
	options       Options
}

type TranscriptMode string

const (
	TranscriptModeCompact TranscriptMode = "compact"
	TranscriptModeFull    TranscriptMode = "full"
	DefaultOutputMaxBytes int64          = 1 << 20
)

type Options struct {
	TranscriptMode TranscriptMode
	OutputMaxBytes int64
	// AgentDir controls where the shared sessions directory is stored. An empty
	// value preserves the legacy workspace-local <workspace>/.agent location.
	AgentDir string
}

func DefaultOptions() Options {
	return Options{TranscriptMode: TranscriptModeCompact, OutputMaxBytes: DefaultOutputMaxBytes}
}

func NormalizeTranscriptMode(value string) TranscriptMode {
	switch TranscriptMode(strings.ToLower(strings.TrimSpace(value))) {
	case TranscriptModeFull:
		return TranscriptModeFull
	default:
		return TranscriptModeCompact
	}
}

func NormalizeOptions(options Options) Options {
	options.TranscriptMode = NormalizeTranscriptMode(string(options.TranscriptMode))
	if options.OutputMaxBytes < 0 {
		options.OutputMaxBytes = DefaultOutputMaxBytes
	}
	return options
}

type Session struct {
	contexts []ContextBoundary
	store    *Store
	meta     Meta
	dir      string
}

func NewStore(workspaceRoot string, configured ...Options) *Store {
	options := DefaultOptions()
	if len(configured) > 0 {
		options = NormalizeOptions(configured[0])
	}
	agentDir := strings.TrimSpace(options.AgentDir)
	if agentDir == "" {
		agentDir = filepath.Join(workspaceRoot, ".agent")
	}
	return &Store{workspaceRoot: filepath.Clean(workspaceRoot), agentDir: filepath.Clean(agentDir), options: options}
}

type CreateOptions struct {
	CreatedVia       string
	Task             string
	Background       bool
	Chat             bool
	ConversationType string
}

func (s *Store) Create(options CreateOptions) (*Session, error) {
	id, err := newSessionID()
	if err != nil {
		return nil, err
	}

	dir, err := s.sessionDir(id)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	session := &Session{
		store: s,
		dir:   dir,
		meta: Meta{StorageVersion: StorageVersion, TranscriptMode: s.options.TranscriptMode,
			ID:               id,
			WorkspaceRoot:    s.workspaceRoot,
			Task:             options.Task,
			CreatedVia:       options.CreatedVia,
			Background:       options.Background,
			Chat:             options.Chat,
			ConversationType: strings.TrimSpace(options.ConversationType),
			Status:           StatusCreated,
			CreatedAt:        now,
			UpdatedAt:        now,
		},
	}
	if err := session.persistMeta(); err != nil {
		return nil, err
	}
	return session, nil
}

func (s *Store) Open(id string) (*Session, error) {
	canonicalID, err := CanonicalID(id)
	if err != nil {
		return nil, err
	}
	dir, err := s.sessionDir(canonicalID)
	if err != nil {
		return nil, err
	}
	// An existing new-layout directory is authoritative, even if damaged.
	// Only fall back when the directory itself does not exist.
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		dir, err = s.legacySessionDir(canonicalID)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, err
	}

	var meta Meta
	if err := json.Unmarshal(content, &meta); err != nil {
		return nil, err
	}
	metaID, err := CanonicalID(meta.ID)
	if err != nil {
		return nil, fmt.Errorf("invalid session metadata id: %w", err)
	}
	if metaID != canonicalID {
		return nil, fmt.Errorf("session metadata id %q does not match requested id %q", meta.ID, canonicalID)
	}
	meta.ID = canonicalID
	if meta.WorkspaceRoot == "" {
		meta.WorkspaceRoot = s.workspaceRoot
	} else if filepath.Clean(meta.WorkspaceRoot) != s.workspaceRoot {
		return nil, fmt.Errorf("%w: session %q belongs to %q, current workspace is %q", ErrWorkspaceMismatch, canonicalID, meta.WorkspaceRoot, s.workspaceRoot)
	}
	saved := &Session{store: s, meta: meta, dir: dir}
	if err := saved.RefreshContexts(); err != nil {
		return nil, err
	}
	// Two legacy files can be either a full audit log plus its snapshot
	// or a compact session awaiting migration. Preserve both when ambiguous.
	if meta.StorageVersion < 0 || meta.StorageVersion > StorageVersion {
		return nil, fmt.Errorf("unsupported session storage version %d", meta.StorageVersion)
	}
	switch meta.TranscriptMode {
	case "":
		saved.meta.TranscriptMode = s.options.TranscriptMode
		for i := saved.ContextNumber(); i >= 0; i-- {
			epoch, _ := saved.ContextAt(i)
			if _, statErr := os.Lstat(epoch.WorkingMessagesPath()); !os.IsNotExist(statErr) {
				saved.meta.TranscriptMode = TranscriptModeFull
				break
			}
		}
	case TranscriptModeCompact, TranscriptModeFull:
	default:
		return nil, fmt.Errorf("unknown session transcript mode %q", meta.TranscriptMode)
	}
	saved.meta.StorageVersion = StorageVersion
	return saved, nil
}

// Delete removes one validated session owned by this store's workspace.
func (s *Store) Delete(id string) error {
	saved, err := s.Open(id)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Dir(saved.Dir()))
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(saved.ID())
}

// List returns sessions belonging to this store's workspace, newest first.
// Invalid entries and sessions owned by another workspace are ignored.
func (s *Store) List(limit int) ([]Meta, error) {
	ids, err := s.sessionIDs()
	if err != nil {
		return nil, err
	}
	metas := make([]Meta, 0, len(ids))
	for _, id := range ids {
		saved, openErr := s.Open(id)
		if openErr != nil {
			if errors.Is(openErr, ErrWorkspaceMismatch) {
				continue
			}
			continue
		}
		if saved.meta.Chat {
			metas = append(metas, saved.meta)
		}
	}
	sort.Slice(metas, func(left, right int) bool { return metas[left].UpdatedAt.After(metas[right].UpdatedAt) })
	if limit > 0 && len(metas) > limit {
		metas = metas[:limit]
	}
	return metas, nil
}

var ErrWorkspaceMismatch = errors.New("session belongs to another workspace")

// CanonicalID trims an externally supplied session ID and verifies it is one
// safe filesystem path component.
func CanonicalID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if err := safepath.ValidateComponent(id); err != nil {
		return "", fmt.Errorf("invalid session id: %w", err)
	}
	return id, nil
}

func (s *Store) sessionDir(id string) (string, error) {
	id, err := CanonicalID(id)
	if err != nil {
		return "", err
	}
	// Resolve from the agent directory's existing parent so first use can create
	// ~/.agent/sessions without weakening symlink containment checks.
	return safepath.Resolve(filepath.Dir(s.agentDir), filepath.Join(filepath.Base(s.agentDir), "sessions", WorkspaceDirectoryName(s.workspaceRoot), id))
}

func newSessionID() (string, error) {
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%s", time.Now().UTC().Format("20060102T150405Z"), hex.EncodeToString(random)), nil
}
