package memory

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"bqagent/internal/privatefile"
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

func (s *Store) Search(query string, kinds []Kind, limit int) ([]Result, error) {
	_, results, err := s.recall(query, kinds, limit, false)
	return results, err
}

// Recall returns both views from one immutable revision, even during edits.
func (s *Store) Recall(query string, kinds []Kind, limit int) ([]Entry, []Result, error) {
	return s.recall(query, kinds, limit, true)
}
func (s *Store) recall(query string, kinds []Kind, limit int, includeActive bool) ([]Entry, []Result, error) {
	// A busy writer or damaged usage data must not hide readable entries.
	_ = s.maybeMaintain(false)
	snapshot, err := s.snapshot()
	if err != nil {
		return nil, nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = DefaultLimit
	}
	query = strings.ToLower(strings.TrimSpace(query))
	matches := map[string]int{}
	if query == "" {
		for _, e := range snapshot.active {
			matches[e.ID] = 0
		}
	}
	for term := range tokenize(query) {
		for _, id := range snapshot.terms[term] {
			matches[id]++
		}
	}
	results := make([]Result, 0, len(matches))
	for id, common := range matches {
		entry := snapshot.entries[id]
		if len(kinds) > 0 && !slices.Contains(kinds, entry.Kind) {
			continue
		}
		score := float64(common)/math.Sqrt(float64(max(1, snapshot.words[id]))) + entry.Confidence
		if strings.Contains(strings.ToLower(entry.Content), query) {
			score += 2
		}
		if entry.Kind == KindDecision || entry.Kind == KindUserPreference {
			score += .25
		}
		results = append(results, Result{Entry: entry, Score: score})
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].Score == results[j].Score {
			return results[i].Entry.ID < results[j].Entry.ID
		}
		return results[i].Score > results[j].Score
	})
	results = results[:min(limit, len(results))]
	for i := range results {
		results[i].Entry = cloneEntry(results[i].Entry)
	}
	s.touch(results)
	if !includeActive {
		return nil, results, nil
	}
	return cloneEntries(snapshot.active), results, nil
}

func (s *Store) Get(id string) (Entry, error) {
	entries, err := s.latest()
	if err != nil {
		return Entry{}, err
	}
	entry, ok := entries[id]
	if !ok {
		return Entry{}, os.ErrNotExist
	}
	entry = cloneEntry(entry)
	used, _ := s.loadUsage()
	applyUsage(&entry, used)
	return entry, nil
}
func (s *Store) Active() ([]Entry, error) {
	snap, err := s.snapshot()
	if err != nil {
		return nil, err
	}
	active := cloneEntries(snap.active)
	used, _ := s.loadUsage()
	for i := range active {
		applyUsage(&active[i], used)
	}
	return active, nil
}
func (s *Store) ListAll() ([]Entry, error) {
	entries, err := s.latest()
	if err != nil {
		return nil, err
	}
	result := make([]Entry, 0, len(entries))
	used, _ := s.loadUsage()
	for _, entry := range entries {
		applyUsage(&entry, used)
		result = append(result, cloneEntry(entry))
	}
	sort.Slice(result, func(i, j int) bool { return result[i].UpdatedAt.After(result[j].UpdatedAt) })
	return result, nil
}

func (s *Store) Compact() (map[string]any, error) {
	if err := s.maybeMaintain(true); err != nil {
		return nil, err
	}
	entries, err := s.Active()
	if err != nil {
		return nil, err
	}
	duplicates := []map[string]any{}
	for i := range entries {
		for j := i + 1; j < len(entries); j++ {
			if sim := similarity(entries[i].Content, entries[j].Content); sim >= .60 {
				duplicates = append(duplicates, map[string]any{"left": entries[i].ID, "right": entries[j].ID, "similarity": sim})
			}
		}
	}
	if err := s.RebuildIndex(); err != nil {
		return nil, err
	}
	return map[string]any{"active": len(entries), "duplicate_candidates": duplicates, "mutated": false}, nil
}

func (s *Store) maybeMaintain(wait bool) error {
	indexPath := filepath.Join(s.dir, "index.json")
	info, err := os.Stat(indexPath)
	if err == nil && time.Since(info.ModTime()) < 7*24*time.Hour {
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if os.IsNotExist(err) {
		// A read against a workspace that has never used structured memory must
		// remain read-only. The directory is created later by an actual write.
		if _, entriesErr := os.Stat(s.EntriesPath()); os.IsNotExist(entriesErr) {
			return nil
		} else if entriesErr != nil {
			return entriesErr
		}
	}
	lock, err := s.acquireWriter(wait)
	if err != nil {
		return err
	}
	defer lock.Close()
	if info, err := os.Stat(indexPath); err == nil && time.Since(info.ModTime()) < 7*24*time.Hour {
		return nil
	}
	entries, err := s.Active()
	if err != nil {
		return err
	}
	used, err := s.loadUsage()
	if err != nil {
		return err
	}
	var stale []Entry
	cutoff := time.Now().UTC().AddDate(0, 0, -180)
	for _, entry := range entries {
		last := entry.UpdatedAt
		if entry.LastUsedAt != nil && entry.LastUsedAt.After(last) {
			last = *entry.LastUsedAt
		}
		if used[entry.ID].After(last) {
			last = used[entry.ID]
		}
		if entry.Kind == KindLesson && last.Before(cutoff) {
			entry.State = "stale"
			entry.Revision++
			entry.SourceRunID = "maintenance"
			entry.UpdatedAt = time.Now().UTC()
			stale = append(stale, entry)
		}
	}
	if len(stale) > 0 {
		if err := s.writeEntries(stale); err != nil {
			return err
		}
	}
	return s.rebuildIndex()
}

func (s *Store) RebuildIndex() error {
	lock, err := s.writer()
	if err != nil {
		return err
	}
	defer lock.Close()
	return s.rebuildIndex()
}
func (s *Store) rebuildIndex() error {
	snap, err := s.snapshot()
	if err != nil {
		return err
	}
	if usage, err := s.loadUsage(); err == nil {
		before := len(usage)
		for id := range usage {
			if snap.entries[id].State != "active" {
				delete(usage, id)
			}
		}
		if len(usage) != before {
			_ = writeJSONAtomic(filepath.Join(s.dir, "usage.json"), usage)
			s.mu.Lock()
			s.touched = usage
			s.mu.Unlock()
		}
	}
	return writeJSONAtomic(filepath.Join(s.dir, "index.json"), Index{Version: 1, UpdatedAt: time.Now().UTC(), Terms: snap.terms})
}

func (s *Store) Migrate() error {
	marker := filepath.Join(s.dir, "migration.json")
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	foundLegacyData := false
	for _, path := range s.legacy {
		content, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		foundLegacyData = true
		for _, block := range splitLegacy(string(content)) {
			if len(block) > MaxContentSize {
				block = block[:MaxContentSize]
			}
			_, _ = s.Add(KindLesson, block, "legacy:"+path, .5, "normal", nil)
		}
	}
	if !foundLegacyData {
		// Merely constructing a runtime (for example while switching the WebUI
		// workspace) must not initialize an otherwise unused local .agent tree.
		return nil
	}
	return writeJSONAtomic(marker, map[string]any{"version": 1, "completed_at": time.Now().UTC()})
}

func readEntries(file *os.File) (map[string]Entry, error) {
	result := map[string]Entry{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		var entry Entry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			return nil, fmt.Errorf("invalid memory record: %w", err)
		} else {
			if old, ok := result[entry.ID]; !ok || entry.Revision >= old.Revision {
				result[entry.ID] = entry
			}
		}
	}
	return result, scanner.Err()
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

func tokenize(value string) map[string]bool {
	value = strings.ToLower(strings.TrimSpace(value))
	out := map[string]bool{}
	var word []rune
	flush := func() {
		if len(word) > 0 {
			out[string(word)] = true
			word = nil
		}
	}
	var han []rune
	flushHan := func() {
		for n := 2; n <= 3; n++ {
			for i := 0; i+n <= len(han); i++ {
				out[string(han[i:i+n])] = true
			}
		}
		if len(han) == 1 {
			out[string(han)] = true
		}
		han = nil
	}
	for _, r := range []rune(value) {
		if unicode.Is(unicode.Han, r) {
			flush()
			han = append(han, r)
			continue
		}
		flushHan()
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			word = append(word, r)
		} else {
			flush()
		}
	}
	flush()
	flushHan()
	return out
}
func similarity(a, b string) float64 {
	aa, bb := tokenize(a), tokenize(b)
	if len(aa) == 0 || len(bb) == 0 {
		return 0
	}
	common := 0
	for k := range aa {
		if bb[k] {
			common++
		}
	}
	return float64(common) / float64(len(aa)+len(bb)-common)
}
func splitLegacy(value string) []string {
	parts := regexp.MustCompile(`(?m)^##+\s+.*$`).Split(value, -1)
	result := []string{}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			result = append(result, part)
		}
	}
	return result
}
func writeJSONAtomic(path string, value any) error {
	content, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return privatefile.WriteFile(path, append(content, '\n'))
}
