package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

func replayableToolCalls(toolCalls []ToolCall) []ToolCall {
	filtered := make([]ToolCall, 0, len(toolCalls))
	for _, toolCall := range toolCalls {
		if strings.TrimSpace(toolCall.ID) == "" || strings.TrimSpace(toolCall.Function.Name) == "" || strings.TrimSpace(toolCall.Function.Arguments) == "" {
			continue
		}
		var arguments map[string]any
		if err := json.Unmarshal([]byte(toolCall.Function.Arguments), &arguments); err != nil || arguments == nil {
			continue
		}
		filtered = append(filtered, toolCall)
	}
	return filtered
}

func (a *Agent) appendEmptyFinalRecovery(messages []map[string]any, prompt string) ([]map[string]any, error) {
	recoveryMessage := map[string]any{
		"role":    "user",
		"content": prompt,
	}
	updated := append(messages, recoveryMessage)
	if err := a.recordMessages(recoveryMessage); err != nil {
		return updated, err
	}
	return updated, nil
}

func (a *Agent) appendTruncatedToolRecovery(messages []map[string]any, toolCalls []ToolCall, attempt int) ([]map[string]any, error) {
	updated := messages
	for _, toolCall := range toolCalls {
		a.emitToolResult(toolCall, truncatedToolBatchError, 0, true)
		var err error
		updated, err = a.appendToolMessage(updated, toolCall.ID, truncatedToolBatchError)
		if err != nil {
			return updated, err
		}
	}
	if attempt > maxTruncatedToolRecoveries {
		return updated, nil
	}
	recoveryMessage := map[string]any{
		"role":    "user",
		"content": "The previous assistant response reached its output-token limit while forming tool calls. No tools from that batch were executed. Reissue every required tool call in one complete response with complete JSON object arguments. Do not assume any side effects occurred.",
	}
	updated = append(updated, recoveryMessage)
	if err := a.recordMessages(recoveryMessage); err != nil {
		return updated, err
	}
	return updated, nil
}

func parseArguments(raw string) (any, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("tool arguments are empty")
	}

	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		if count := concatenatedArgumentObjects(raw); count > 1 {
			return nil, fmt.Errorf("%w; arguments contain %d concatenated JSON objects. This tool call was not executed. Reissue each intended operation as a separate tool call with a unique call ID and exactly one JSON object in arguments. Do not concatenate objects or discard any intended operation", err, count)
		}
		return nil, err
	}
	return parsed, nil
}

// Count only a complete sequence of objects. Never silently accept a valid
// prefix, combine duplicate keys, or choose one command from malformed input.
func concatenatedArgumentObjects(raw string) int {
	return len(concatenatedToolArgumentObjects(raw, 0))
}

func requireStringArgument(toolName string, args map[string]any, key string) (string, error) {
	value, ok := args[key]
	if !ok {
		return "", fmt.Errorf("tool %q missing required argument %q", toolName, key)
	}

	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("tool %q argument %q must be a string", toolName, key)
	}
	return text, nil
}
