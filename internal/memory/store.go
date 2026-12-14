package memory

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	MaxEntries     = 500
	MaxContentSize = 2000
	MaxTotalSize   = 256 << 10
	DefaultLimit   = 12
)

type Kind string

const (
	KindUserPreference Kind = "user_preference"
	KindProjectFact    Kind = "project_fact"
	KindLesson         Kind = "lesson"
	KindDecision       Kind = "decision"
)

type Entry struct {
	ID                  string         `json:"id"`
	Revision            int            `json:"revision"`
	Kind                Kind           `json:"kind"`
	Content             string         `json:"content"`
	SourceRunID         string         `json:"source_run_id,omitempty"`
	Confidence          float64        `json:"confidence"`
	CreatedAt           time.Time      `json:"created_at"`
	UpdatedAt           time.Time      `json:"updated_at"`
	LastUsedAt          *time.Time     `json:"last_used_at,omitempty"`
	SupersededRevisions map[string]int `json:"superseded_revisions,omitempty"`
	Supersedes          []string       `json:"supersedes,omitempty"`
	State               string         `json:"state"`
	Sensitivity         string         `json:"sensitivity"`
	ConfirmedAt         *time.Time     `json:"confirmed_at,omitempty"`
}

type Result struct {
	Entry Entry   `json:"entry"`
	Score float64 `json:"score"`
}

type Index struct {
	Version   int                 `json:"version"`
	UpdatedAt time.Time           `json:"updated_at"`
	Terms     map[string][]string `json:"terms"`
}

type Store struct {
	mu      sync.Mutex
	cache   *snapshot
	touched map[string]time.Time
	dir     string
	legacy  []string
}

func NewStore(dir string, legacyPaths ...string) *Store { return &Store{dir: dir, legacy: legacyPaths} }
func (s *Store) EntriesPath() string                    { return filepath.Join(s.dir, "entries.jsonl") }

// Reject missing targets without initializing storage. Re-read after locking.
func (s *Store) entryWriter(id string) (*os.File, error) {
	if strings.TrimSpace(id) == "" {
		return nil, os.ErrNotExist
	}
	if _, err := os.Stat(s.EntriesPath()); err != nil {
		return nil, err
	}
	return s.writer()
}

func (s *Store) Add(kind Kind, content, source string, confidence float64, sensitivity string, supersedes []string) (Entry, error) {
	content = strings.TrimSpace(content)
	if !validKind(kind) {
		return Entry{}, fmt.Errorf("invalid memory kind %q", kind)
	}
	if content == "" || len(content) > MaxContentSize {
		return Entry{}, fmt.Errorf("memory content must contain 1-%d characters", MaxContentSize)
	}
	if containsSecret(content) {
		return Entry{}, fmt.Errorf("memory content appears to contain a secret and was rejected")
	}
	lock, err := s.writer()
	if err != nil {
		return Entry{}, err
	}
	defer lock.Close()

	entries, err := s.Active()
	if err != nil {
		return Entry{}, err
	}
	for _, entry := range entries {
		sim := similarity(entry.Content, content)
		if sim >= .92 && !contains(supersedes, entry.ID) {
			return Entry{}, fmt.Errorf("duplicate memory conflicts with %s", entry.ID)
		}
		if sim >= .70 && !contains(supersedes, entry.ID) {
			return Entry{}, fmt.Errorf("potential memory conflict with %s; replace it or include it in supersedes", entry.ID)
		}
	}
	if confidence <= 0 {
		confidence = .8
	}
	if confidence > 1 {
		confidence = 1
	}
	now := time.Now().UTC()
	state := "active"
	sensitivity = strings.ToLower(strings.TrimSpace(sensitivity))
	if sensitivity == "" {
		sensitivity = "normal"
	}
	if sensitivity == "sensitive" {
		state = "pending"
	}
	entry := Entry{ID: newID(), Revision: 1, Kind: kind, Content: content, SourceRunID: source, Confidence: confidence, CreatedAt: now, UpdatedAt: now, Supersedes: supersedes, State: state, Sensitivity: sensitivity}
	if err := s.captureRevisions(&entry); err != nil {
		return Entry{}, err
	}
	if err := s.commitEntry(entry, true); err != nil {
		return Entry{}, err
	}
	return entry, nil
}

func (s *Store) Replace(id string, kind Kind, content, source string, confidence float64, supersedes []string) (Entry, error) {
	if kind != "" && !validKind(kind) {
		return Entry{}, fmt.Errorf("invalid memory kind %q", kind)
	}
	content = strings.TrimSpace(content)
	if content == "" || len(content) > MaxContentSize {
		return Entry{}, fmt.Errorf("invalid memory content")
	}
	if containsSecret(content) {
		return Entry{}, fmt.Errorf("memory content appears to contain a secret and was rejected")
	}
	lock, err := s.entryWriter(id)
	if err != nil {
		return Entry{}, err
	}
	defer lock.Close()

	current, err := s.Get(id)
	if err != nil {
		return Entry{}, err
	}
	if kind == "" {
		kind = current.Kind
	}
	now := time.Now().UTC()
	current.Revision++
	current.Kind = kind
	current.Content = content
	current.SourceRunID = source
	current.UpdatedAt = now
	current.Supersedes = supersedes
	current.SupersededRevisions = nil
	if confidence > 0 {
		current.Confidence = math.Min(confidence, 1)
	}
	if err := s.captureRevisions(&current); err != nil {
		return Entry{}, err
	}
	if err := s.commitEntry(current, true); err != nil {
		return Entry{}, err
	}
	return current, nil
}

func (s *Store) Remove(id, source, state string) (Entry, error) {
	lock, err := s.entryWriter(id)
	if err != nil {
		return Entry{}, err
	}
	defer lock.Close()

	entry, err := s.Get(id)
	if err != nil {
		return Entry{}, err
	}
	entry.Revision++
	entry.State = state
	if entry.State == "" {
		entry.State = "removed"
	}
	entry.SourceRunID = source
	entry.UpdatedAt = time.Now().UTC()
	if err := s.commitEntry(entry, false); err != nil {
		return Entry{}, err
	}
	return entry, nil
}

func (s *Store) Confirm(id, source string) (Entry, error) {
	lock, err := s.entryWriter(id)
	if err != nil {
		return Entry{}, err
	}
	defer lock.Close()

	entry, err := s.Get(id)
	if err != nil {
		return Entry{}, err
	}
	if entry.State != "pending" {
		return Entry{}, fmt.Errorf("memory %s is not pending", id)
	}
	now := time.Now().UTC()
	entry.Revision++
	entry.State = "active"
	entry.ConfirmedAt = &now
	entry.UpdatedAt = now
	entry.SourceRunID = source
	if err := s.commitEntry(entry, true); err != nil {
		return Entry{}, err
	}
	return entry, nil
}

var secretPattern = regexp.MustCompile(`(?i)(api[_ -]?key|password|passwd|secret|bearer|authorization|cookie|token)\s*[:=]\s*\S+`)

func containsSecret(value string) bool { return secretPattern.MatchString(value) }
func validKind(kind Kind) bool {
	return kind == KindUserPreference || kind == KindProjectFact || kind == KindLesson || kind == KindDecision
}
func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
func newID() string { b := make([]byte, 5); _, _ = rand.Read(b); return "mem_" + hex.EncodeToString(b) }
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
