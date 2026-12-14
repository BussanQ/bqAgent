package memory

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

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
