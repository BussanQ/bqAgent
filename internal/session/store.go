package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"bqagent/internal/atomicfile"
	"bqagent/internal/privatefile"
	"bqagent/internal/safepath"
	"bqagent/internal/turn"
)

type Status string

const (
	StatusCreated   Status = "created"
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
)

const StorageVersion = 1

type Meta struct {
	StorageVersion      int            `json:"storage_version,omitempty"`
	TranscriptMode      TranscriptMode `json:"transcript_mode,omitempty"`
	CreatedVia          string         `json:"created_via,omitempty"`
	ForkedFrom          *ForkOrigin    `json:"forked_from,omitempty"`
	LastTurnOutcome     *turn.Outcome  `json:"last_turn_outcome,omitempty"`
	FastMode            bool           `json:"fast_mode,omitempty"`
	ID                  string         `json:"id"`
	WorkspaceRoot       string         `json:"workspace_root"`
	Task                string         `json:"task,omitempty"`
	Background          bool           `json:"background,omitempty"`
	Chat                bool           `json:"chat,omitempty"`
	Status              Status         `json:"status"`
	CreatedAt           time.Time      `json:"created_at"`
	UpdatedAt           time.Time      `json:"updated_at"`
	LastError           string         `json:"last_error,omitempty"`
	LastRunID           string         `json:"last_run_id,omitempty"`
	CurrentModel        string         `json:"current_model,omitempty"`
	CurrentMode         string         `json:"current_mode,omitempty"`
	ConversationType    string         `json:"conversation_type,omitempty"`
	PromptSchemaVersion int            `json:"prompt_schema_version,omitempty"`
	PromptStableHash    string         `json:"prompt_stable_hash,omitempty"`
	PromptMessageCount  int            `json:"prompt_message_count,omitempty"`
}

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

type ContextCheckpoint struct {
	Summary                string           `json:"summary"`
	TailMessages           []map[string]any `json:"tail_messages"`
	SystemPrompt           string           `json:"system_prompt,omitempty"`
	PromptStableHash       string           `json:"prompt_stable_hash,omitempty"`
	PromptMessageCount     int              `json:"prompt_message_count,omitempty"`
	SourceTranscriptSHA256 string           `json:"source_transcript_sha256,omitempty"`
	SourceTranscriptSize   int64            `json:"source_transcript_size,omitempty"`
	UpdatedAt              time.Time        `json:"updated_at"`
}

// TranscriptProvenance identifies the exact raw messages.jsonl content used to
// build a context checkpoint. ModTime is retained only for legacy checkpoints
// that predate the content-based fields.
type TranscriptProvenance struct {
	SHA256  string
	Size    int64
	ModTime time.Time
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

func (session *Session) SaveCheckpoint(checkpoint ContextCheckpoint) error {
	if err := privatefile.MkdirAll(session.Dir()); err != nil {
		return err
	}
	content, err := json.MarshalIndent(checkpoint, "", "  ")
	if err != nil {
		return err
	}
	content = append(content, '\n')
	return atomicfile.Write(session.CheckpointPath(), content, privatefile.FileMode)
}

func (session *Session) LoadCheckpoint() (ContextCheckpoint, error) {
	content, err := os.ReadFile(session.CheckpointPath())
	if err != nil {
		return ContextCheckpoint{}, err
	}
	var checkpoint ContextCheckpoint
	if err := json.Unmarshal(content, &checkpoint); err != nil {
		return ContextCheckpoint{}, err
	}
	return checkpoint, nil
}

func (session *Session) SaveCheckpointSummary(summary string, tailMessages []map[string]any, systemPrompt string) error {
	return session.SaveCheckpointSummaryWithPrompt(summary, tailMessages, systemPrompt, "", 1)
}

func (session *Session) SaveCheckpointSummaryWithPrompt(summary string, tailMessages []map[string]any, systemPrompt, stableHash string, promptMessageCount int) error {
	provenance, err := session.LoadTranscriptProvenance()
	if err != nil {
		return err
	}

	clonedTail := make([]map[string]any, len(tailMessages))
	for i, message := range tailMessages {
		copyMessage := make(map[string]any, len(message))
		for key, value := range message {
			copyMessage[key] = value
		}
		clonedTail[i] = copyMessage
	}
	checkpoint := ContextCheckpoint{
		Summary:                strings.TrimSpace(summary),
		TailMessages:           clonedTail,
		SystemPrompt:           systemPrompt,
		PromptStableHash:       strings.TrimSpace(stableHash),
		PromptMessageCount:     promptMessageCount,
		SourceTranscriptSHA256: provenance.SHA256,
		SourceTranscriptSize:   provenance.Size,
		UpdatedAt:              time.Now().UTC(),
	}
	return session.SaveCheckpoint(checkpoint)
}

func (session *Session) OpenOutputFile() (*os.File, error) {
	if err := privatefile.MkdirAll(session.Dir()); err != nil {
		return nil, err
	}
	return privatefile.OpenFile(session.OutputPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND)
}

func (session *Session) TrimOutputLog() error {
	limit := session.store.options.OutputMaxBytes
	if limit <= 0 {
		return nil
	}
	file, err := os.Open(session.OutputPath())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	if info.Size() <= limit {
		return file.Close()
	}
	if _, err := file.Seek(info.Size()-limit, io.SeekStart); err != nil {
		_ = file.Close()
		return err
	}
	tail, err := io.ReadAll(file)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if index := bytes.IndexByte(tail, '\n'); index >= 0 && index+1 < len(tail) {
		tail = tail[index+1:]
	}
	return writeFileAtomic(session.OutputPath(), tail, privatefile.FileMode)
}

type maintenanceRun struct {
	done   chan struct{}
	errors []error
}

var maintenanceByWorkspace sync.Map

// Maintenance is optional. Multiple callers requesting the same workspace
// and retention policy share a scan, and busy sessions are left untouched.
func (s *Store) MaintainExistingSessions() []error {
	if s == nil || s.options.TranscriptMode != TranscriptModeCompact {
		return nil
	}
	key := struct {
		root, agent string
		limit       int64
	}{s.workspaceRoot, s.agentDir, s.options.OutputMaxBytes}
	run := &maintenanceRun{done: make(chan struct{})}
	if current, ok := maintenanceByWorkspace.LoadOrStore(key, run); ok {
		running := current.(*maintenanceRun)
		<-running.done
		return append([]error(nil), running.errors...)
	}
	defer close(run.done)
	defer maintenanceByWorkspace.Delete(key)
	run.errors = s.maintainExisting()
	return append([]error(nil), run.errors...)
}

func (s *Store) maintainExisting() []error {
	ids, err := s.sessionIDs()
	if err != nil {
		return []error{err}
	}
	errorsFound := make([]error, 0)
	for _, id := range ids {
		if err := s.maintain(id); err != nil && !errors.Is(err, ErrWorkspaceMismatch) && !errors.Is(err, ErrContextBusy) && !errors.Is(err, ErrRewindPending) {
			errorsFound = append(errorsFound, fmt.Errorf("session %s: %w", id, err))
		}
	}
	return errorsFound
}

func (s *Store) maintain(id string) error {
	saved, release, err := s.OpenForWrite(id)
	if errors.Is(err, os.ErrNotExist) {
		// A creator may have discarded an unused session since enumeration.
		// Still report missing metadata in a directory that exists.
		dir, dirErr := s.sessionDir(id)
		legacy, legacyErr := s.legacySessionDir(id)
		if dirErr == nil && legacyErr == nil {
			_, currentErr := os.Lstat(dir)
			_, oldErr := os.Lstat(legacy)
			if os.IsNotExist(currentErr) && os.IsNotExist(oldErr) {
				return nil
			}
		}
	}
	if err != nil {
		return err
	}
	defer release()
	if saved.Meta().Status == StatusRunning || saved.TranscriptMode() != TranscriptModeCompact {
		return nil
	}
	if _, err = os.Stat(saved.WorkingMessagesPath()); err == nil {
		if _, err = saved.loadSeparateWorkingMessages(); err != nil {
			return err
		}
		if _, _, err = saved.LoadResumableMessages(); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return saved.TrimOutputLog()
}

func (session *Session) MarkRunning() error {
	return session.updateStatus(StatusRunning, "")
}

// MarkTurnEnded preserves the distinction between success and a recoverable stop.
func (session *Session) MarkTurnEnded(outcome turn.Outcome) error {
	message := ""
	if outcome.Status == turn.Failed {
		message = outcome.Reason
	}
	session.meta.LastTurnOutcome = &outcome
	return session.updateStatus(Status(outcome.Status), message)
}

func (session *Session) MarkCompleted() error {
	return session.MarkTurnEnded(turn.Outcome{Status: turn.Completed})
}

func (session *Session) MarkFailed(err error) error {
	message := ""
	if err != nil {
		message = err.Error()
	}
	outcome := turn.Outcome{}
	status := turn.Failed
	if errors.Is(err, context.Canceled) {
		status = turn.Interrupted
	}
	outcome.Set(status, message)
	return session.MarkTurnEnded(outcome)
}

func (session *Session) SetLastRunID(runID string) error {
	session.meta.LastRunID = strings.TrimSpace(runID)
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) SetFastMode(enabled bool) error {
	previous := session.meta
	session.meta.FastMode = enabled
	session.meta.UpdatedAt = time.Now().UTC()
	if err := session.persistMeta(); err != nil {
		session.meta = previous
		return err
	}
	return nil
}

func (session *Session) SetCurrentModel(model string) error {
	session.meta.CurrentModel = strings.TrimSpace(model)
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) SetCurrentMode(mode string) error {
	session.meta.CurrentMode = strings.TrimSpace(mode)
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) SetConversationType(conversationType string) error {
	session.meta.ConversationType = strings.TrimSpace(conversationType)
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) SetPromptSnapshot(schemaVersion int, stableHash string, messageCount int) error {
	session.meta.PromptSchemaVersion = schemaVersion
	session.meta.PromptStableHash = strings.TrimSpace(stableHash)
	session.meta.PromptMessageCount = messageCount
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) updateStatus(status Status, lastError string) error {
	session.meta.Status = status
	session.meta.LastError = lastError
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) persistMeta() error {
	if err := privatefile.MkdirAll(session.Dir()); err != nil {
		return err
	}

	content, err := json.MarshalIndent(session.meta, "", "  ")
	if err != nil {
		return err
	}
	content = append(content, '\n')
	return atomicfile.Write(filepath.Join(session.Dir(), "meta.json"), content, privatefile.FileMode)
}

func newSessionID() (string, error) {
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%s", time.Now().UTC().Format("20060102T150405Z"), hex.EncodeToString(random)), nil
}

// RecordCandidate stores audit-only rows in full mode. Records.Add excludes
// them from both conversation history and resumable model input.
func (session *Session) RecordCandidate(row map[string]any) error {
	if session.TranscriptMode() != TranscriptModeFull {
		return nil
	}
	return session.RecordMessage(row)
}
