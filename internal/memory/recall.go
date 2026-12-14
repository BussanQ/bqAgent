package memory

import (
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"unicode"
)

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
