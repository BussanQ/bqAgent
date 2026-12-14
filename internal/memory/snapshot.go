package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"bqagent/internal/privatefile"
)

// Entries are immutable after publication. The file identity detects atomic
// replacement by other processes even if the byte count did not change.
type snapshot struct {
	info    os.FileInfo
	entries map[string]Entry
	active  []Entry
	terms   map[string][]string
	words   map[string]int
}

func cloneEntry(e Entry) Entry {
	e.Supersedes = slices.Clone(e.Supersedes)
	e.SupersededRevisions = maps.Clone(e.SupersededRevisions)
	if e.ConfirmedAt != nil {
		v := *e.ConfirmedAt
		e.ConfirmedAt = &v
	}
	if e.LastUsedAt != nil {
		v := *e.LastUsedAt
		e.LastUsedAt = &v
	}
	return e
}

func cloneEntries(entries []Entry) []Entry {
	out := make([]Entry, len(entries))
	for i, e := range entries {
		out[i] = cloneEntry(e)
	}
	return out
}

func (s *Store) snapshot() (*snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Stat(s.EntriesPath())
	if errors.Is(err, os.ErrNotExist) {
		s.cache = nil
		return &snapshot{entries: map[string]Entry{}, terms: map[string][]string{}, words: map[string]int{}}, nil
	}
	if err != nil {
		return nil, err
	}
	if old := s.cache; old != nil && os.SameFile(old.info, info) && old.info.Size() == info.Size() && old.info.ModTime().Equal(info.ModTime()) {
		return old, nil
	}
	f, err := os.Open(s.EntriesPath())
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return nil, err
	}
	entries, err := readEntries(f)
	if err != nil {
		return nil, err
	}
	snap := &snapshot{info: info, entries: entries, terms: map[string][]string{}, words: map[string]int{}}
	for id, e := range entries {
		if e.State != "active" {
			continue
		}
		snap.active = append(snap.active, e)
		terms := tokenize(e.Content)
		snap.words[id] = len(terms)
		for t := range terms {
			snap.terms[t] = append(snap.terms[t], id)
		}
	}
	sort.Slice(snap.active, func(i, j int) bool { return snap.active[i].UpdatedAt.After(snap.active[j].UpdatedAt) })
	s.cache = snap
	return snap, nil
}

func (s *Store) latest() (map[string]Entry, error) {
	snap, err := s.snapshot()
	if err != nil {
		return nil, err
	}
	return snap.entries, nil
}

func (s *Store) writer() (*os.File, error) { return s.acquireWriter(true) }
func (s *Store) acquireWriter(wait bool) (*os.File, error) {
	if err := privatefile.MkdirAll(s.dir); err != nil {
		return nil, err
	}
	f, err := privatefile.OpenFile(filepath.Join(s.dir, ".write.lock"), os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		err = privatefile.TryLockFile(f, true)
		if err == nil {
			return f, nil
		}
		if !wait || !errors.Is(err, privatefile.ErrLockBusy) || time.Now().After(deadline) {
			f.Close()
			return nil, err
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func applyUsage(e *Entry, usage map[string]time.Time) {
	if last, ok := usage[e.ID]; ok && (e.LastUsedAt == nil || e.LastUsedAt.Before(last)) {
		e.LastUsedAt = &last
	}
}

// A confirmation may come much later than the pending proposal. A change
// to a target invalidates the proposal instead of silently retiring new work.
func (s *Store) captureRevisions(e *Entry) error {
	if e.State != "pending" || len(e.Supersedes) == 0 {
		return nil
	}
	entries, err := s.latest()
	if err != nil {
		return err
	}
	e.SupersededRevisions = make(map[string]int)
	for _, id := range e.Supersedes {
		target := entries[id]
		if target.State != "active" {
			return fmt.Errorf("memory %s is not active", id)
		}
		e.SupersededRevisions[id] = target.Revision
	}
	return nil
}

// commitEntry runs under the directory writer lease. A replacement and all
// retirements become visible together at the atomic rename.
func (s *Store) commitEntry(e Entry, replace bool) error {
	latest, err := s.latest()
	if err != nil {
		return err
	}
	if latest[e.ID].Revision+1 != e.Revision {
		return fmt.Errorf("stale memory revision for %s", e.ID)
	}
	batch := []Entry{e}
	if replace && e.State == "active" {
		bytes, count := len(e.Content), 1
		retired := make(map[string]bool)
		for _, id := range e.Supersedes {
			if retired[id] {
				continue
			}
			if id == e.ID {
				return errors.New("memory cannot supersede itself")
			}
			old, ok := latest[id]
			if !ok {
				return fmt.Errorf("unknown superseded memory %s", id)
			}
			if expected, ok := e.SupersededRevisions[id]; ok && old.Revision != expected {
				return fmt.Errorf("memory %s changed while awaiting confirmation", id)
			}
			if old.State != "active" {
				return fmt.Errorf("memory %s is no longer active", id)
			}
			retired[id] = true
			old.Revision++
			old.State = "superseded"
			old.SourceRunID, old.UpdatedAt = e.SourceRunID, e.UpdatedAt
			batch = append(batch, old)
		}
		for id, old := range latest {
			if old.State == "active" && id != e.ID && !retired[id] {
				count++
				bytes += len(old.Content)
			}
		}
		if count > MaxEntries || bytes > MaxTotalSize {
			return errors.New("memory capacity reached")
		}
	}
	if err := s.writeEntries(batch); err != nil {
		return err
	}
	// A derived index can be rebuilt. A failed index refresh must not cause
	// callers to repeat an already committed mutation.
	_ = s.rebuildIndex()
	return nil
}

func (s *Store) writeEntries(batch []Entry) error {
	return privatefile.WriteFunc(s.EntriesPath(), func(w io.Writer) error {
		f, err := os.Open(s.EntriesPath())
		if err == nil {
			defer f.Close()
			n, err := io.Copy(w, f)
			if err != nil {
				return err
			}
			if n > 0 {
				var b [1]byte
				if _, err = f.ReadAt(b[:], n-1); err != nil {
					return err
				}
				if b[0] != '\n' {
					if _, err = w.Write([]byte{'\n'}); err != nil {
						return err
					}
				}
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		enc := json.NewEncoder(w)
		for _, e := range batch {
			if err := enc.Encode(e); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) loadUsage() (map[string]time.Time, error) {
	var values map[string]time.Time
	data, err := os.ReadFile(filepath.Join(s.dir, "usage.json"))
	if err == nil {
		err = json.Unmarshal(data, &values)
	}
	if os.IsNotExist(err) {
		err = nil
	}
	if values == nil {
		values = make(map[string]time.Time)
	}
	return values, err
}

// Usage is advisory. Coalesce hits to at most one write per ID per hour.
// Never append an old copy of the content to update access time.
func (s *Store) touch(results []Result) {
	if len(results) == 0 {
		return
	}
	now := time.Now().UTC()
	for i := range results {
		results[i].Entry.LastUsedAt = new(now)
	}
	s.mu.Lock()
	needsWrite := false
	for _, r := range results {
		if now.Sub(s.touched[r.Entry.ID]) >= time.Hour {
			needsWrite = true
			break
		}
	}
	s.mu.Unlock()
	if !needsWrite {
		return
	}
	lock, err := s.acquireWriter(false)
	if err != nil {
		return
	}
	defer lock.Close()
	used, err := s.loadUsage()
	if err != nil {
		return
	}
	latest, err := s.latest()
	if err != nil {
		return
	}
	changed := false
	for _, r := range results {
		if current := latest[r.Entry.ID]; current.State != "active" || current.Revision != r.Entry.Revision {
			continue
		}
		if now.Sub(used[r.Entry.ID]) >= time.Hour {
			used[r.Entry.ID] = now
			changed = true
		}
	}
	s.publishUsage(used, changed)
}

// Only cache usage that is already on disk or was successfully persisted.
// The caller holds the writer lock.
func (s *Store) publishUsage(used map[string]time.Time, changed bool) {
	if changed && writeJSONAtomic(filepath.Join(s.dir, "usage.json"), used) != nil {
		return
	}
	s.mu.Lock()
	s.touched = used
	s.mu.Unlock()
}
