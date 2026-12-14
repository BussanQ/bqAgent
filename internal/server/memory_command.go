package server

import (
	"encoding/json"
	"fmt"
	"strings"
)

func (service *Service) handleMemoryCommand(message, runID string) (string, bool, error) {
	fields := strings.Fields(strings.TrimSpace(message))
	if len(fields) == 0 || strings.ToLower(fields[0]) != "/memory" {
		return "", false, nil
	}
	if service.memoryStore == nil {
		return "", true, fmt.Errorf("memory store is unavailable")
	}
	if len(fields) < 2 {
		return "", true, fmt.Errorf("usage: /memory list|search|confirm|compact")
	}
	encode := func(value any) (string, error) {
		content, err := json.MarshalIndent(value, "", "  ")
		return string(content), err
	}
	switch strings.ToLower(fields[1]) {
	case "list":
		entries, err := service.memoryStore.ListAll()
		if err != nil {
			return "", true, err
		}
		content, err := encode(entries)
		return content, true, err
	case "search":
		if len(fields) < 3 {
			return "", true, fmt.Errorf("search query is required")
		}
		results, err := service.memoryStore.Search(strings.Join(fields[2:], " "), nil, 12)
		if err != nil {
			return "", true, err
		}
		content, err := encode(results)
		return content, true, err
	case "confirm":
		if len(fields) < 3 {
			return "", true, fmt.Errorf("memory id is required")
		}
		entry, err := service.memoryStore.Confirm(fields[2], runID)
		if err != nil {
			return "", true, err
		}
		content, err := encode(entry)
		return content, true, err
	case "compact":
		report, err := service.memoryStore.Compact()
		if err != nil {
			return "", true, err
		}
		content, err := encode(report)
		return content, true, err
	default:
		return "", true, fmt.Errorf("unknown /memory action %q", fields[1])
	}
}
