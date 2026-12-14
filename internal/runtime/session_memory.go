package runtime

import (
	"fmt"
	"sort"
	"strings"

	appmemory "bqagent/internal/memory"
)

func SessionContext(query, initial string, stores ...*appmemory.Store) string {
	parts := make([]string, 0, 2)
	if strings.TrimSpace(initial) != "" {
		parts = append(parts, initial)
	}
	if snapshot := relevantStructuredMemory(query, stores...); snapshot != "" {
		parts = append(parts, snapshot)
	}
	return strings.Join(parts, "\n\n")
}

func relevantStructuredMemory(query string, sources ...*appmemory.Store) string {
	stores := uniqueMemoryStores(sources...)
	if len(stores) == 0 {
		return ""
	}
	var entries []appmemory.Entry
	var results []appmemory.Result
	for _, store := range stores {
		active, found, err := store.Recall(query, nil, 12)
		if err != nil {
			continue
		}
		entries = append(entries, active...)
		results = append(results, found...)
	}
	sort.Slice(entries, func(left, right int) bool {
		if entries[left].Kind != entries[right].Kind {
			return entries[left].Kind < entries[right].Kind
		}
		return entries[left].ID < entries[right].ID
	})
	sort.SliceStable(results, func(left, right int) bool {
		if results[left].Score != results[right].Score {
			return results[left].Score > results[right].Score
		}
		return results[left].Entry.ID < results[right].Entry.ID
	})
	var memory strings.Builder
	memory.WriteString("# Relevant structured memory\n")
	seen := map[string]bool{}
	for _, entry := range entries {
		if entry.Kind != appmemory.KindDecision && entry.Kind != appmemory.KindUserPreference {
			continue
		}
		line := fmt.Sprintf("- [%s/%s] %s\n", entry.ID, entry.Kind, entry.Content)
		if memory.Len()+len(line) > 6000 {
			break
		}
		memory.WriteString(line)
		seen[entry.ID] = true
	}
	for _, result := range results {
		if seen[result.Entry.ID] {
			continue
		}
		line := fmt.Sprintf("- [%s/%s] %s\n", result.Entry.ID, result.Entry.Kind, result.Entry.Content)
		if memory.Len()+len(line) > 6000 {
			break
		}
		memory.WriteString(line)
		seen[result.Entry.ID] = true
	}
	if memory.Len() <= len("# Relevant structured memory\n") {
		return ""
	}
	return strings.TrimSpace(memory.String())
}

func uniqueMemoryStores(stores ...*appmemory.Store) []*appmemory.Store {
	seen := map[*appmemory.Store]bool{}
	out := make([]*appmemory.Store, 0, len(stores))
	for _, store := range stores {
		if store == nil || seen[store] {
			continue
		}
		seen[store] = true
		out = append(out, store)
	}
	return out
}
