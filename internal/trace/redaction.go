package trace

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

func HashText(value string) string { return HashBytes([]byte(value)) }

func HashBytes(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

func HashJSON(value any) string {
	content, _ := json.Marshal(value)
	return HashBytes(content)
}

func NewID(prefix string) string {
	random := make([]byte, 5)
	_, _ = rand.Read(random)
	return fmt.Sprintf("%s_%s_%s", prefix, time.Now().UTC().Format("20060102T150405.000000000Z"), hex.EncodeToString(random))
}

var sensitiveKey = regexp.MustCompile(`(?i)(token|password|passwd|secret|authorization|cookie|api[_-]?key|credential)`)

func RedactMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	output := make(map[string]any, len(input))
	for key, value := range input {
		if sensitiveKey.MatchString(key) {
			output[key] = "[REDACTED]"
			continue
		}
		output[key] = redactValue(value)
	}
	return output
}

func redactValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return RedactMap(typed)
	case []any:
		result := make([]any, len(typed))
		for i, item := range typed {
			result[i] = redactValue(item)
		}
		return result
	case string:
		return Summarize(typed, 16*1024)
	default:
		return value
	}
}

func Summarize(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 || len(value) <= limit {
		return value
	}
	half := limit / 2
	return value[:half] + "\n... [truncated] ...\n" + value[len(value)-(limit-half):]
}

func ClassifyError(err error) string {
	if err == nil {
		return ""
	}
	type categorizedError interface {
		ErrorCategory() string
	}
	var categorized categorizedError
	if errors.As(err, &categorized) && strings.TrimSpace(categorized.ErrorCategory()) != "" {
		return categorized.ErrorCategory()
	}
	text := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, os.ErrPermission), strings.Contains(text, "permission"):
		return "persistence"
	case strings.Contains(text, "deadline"), strings.Contains(text, "timeout"):
		return "timeout"
	case strings.Contains(text, "canceled"), strings.Contains(text, "cancelled"):
		return "canceled"
	case strings.Contains(text, "invalid json"), strings.Contains(text, "arguments"):
		return "tool_arguments"
	case strings.Contains(text, "unknown tool"):
		return "tool_unknown"
	case strings.Contains(text, "chat completions request"):
		return "model_transport"
	case strings.Contains(text, "response contained no choices"), strings.Contains(text, "decode"):
		return "model_protocol"
	case strings.Contains(text, "external agent"), strings.Contains(text, "acp"):
		return "external_agent"
	case strings.Contains(text, "verifier"):
		return "verifier"
	default:
		return "tool_execution"
	}
}
