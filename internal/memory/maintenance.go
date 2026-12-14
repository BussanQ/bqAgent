package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"bqagent/internal/privatefile"
)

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
			s.publishUsage(usage, true)
		}
	}
	return writeJSONAtomic(filepath.Join(s.dir, "index.json"), Index{Version: 1, UpdatedAt: time.Now().UTC(), Terms: snap.terms})
}

func writeJSONAtomic(path string, value any) error {
	content, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return privatefile.WriteFile(path, append(content, '\n'))
}
