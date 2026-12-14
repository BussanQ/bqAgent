package agent

import (
	"strings"
	"unicode/utf8"
)

func cloneContentParts(parts []any) []any {
	cloned := make([]any, len(parts))
	for index, part := range parts {
		cloned[index] = cloneContentValue(part)
	}
	return cloned
}

func cloneContentValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(typed))
		for key, item := range typed {
			result[key] = cloneContentValue(item)
		}
		return result
	case []any:
		return cloneContentParts(typed)
	default:
		return value
	}
}

func dropOldestImagePart(messages []map[string]any) bool {
	for _, message := range messages {
		parts, ok := message["content"].([]any)
		if !ok {
			continue
		}
		for index, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok || !isImageContentPart(part) {
				continue
			}
			parts = append(parts[:index], parts[index+1:]...)
			if !hasTextContentPart(parts) {
				parts = append([]any{map[string]any{"type": "text", "text": "Earlier image attachment omitted to fit context budget."}}, parts...)
			}
			message["content"] = parts
			return true
		}
	}
	return false
}

func isImageContentPart(part map[string]any) bool {
	partType, _ := part["type"].(string)
	partType = strings.ToLower(strings.TrimSpace(partType))
	return strings.Contains(partType, "image") || part["image_url"] != nil
}

func hasTextContentPart(parts []any) bool {
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		partType, _ := part["type"].(string)
		text, _ := part["text"].(string)
		if strings.Contains(strings.ToLower(partType), "text") && strings.TrimSpace(text) != "" {
			return true
		}
	}
	return false
}

func truncateTextMiddle(text string, maxChars int) string {
	if maxChars <= 0 || len(text) <= maxChars {
		return text
	}
	marker := "\n... [content truncated to fit context budget] ...\n"
	if maxChars <= len(marker)+2 {
		for maxChars > 0 && !utf8.RuneStart(text[maxChars]) {
			maxChars--
		}
		return text[:maxChars]
	}
	available := maxChars - len(marker)
	head := available * 2 / 3
	tailStart := len(text) - (available - head)
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	return text[:head] + marker + text[tailStart:]
}
