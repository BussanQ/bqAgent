package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

func ensureSystemPromptMessage(messages []map[string]any, systemPrompt string) []map[string]any {
	return ensurePromptSnapshotMessages(messages, PromptSnapshot{Stable: systemPrompt, StableHash: hashPromptText(systemPrompt)})
}

func ensurePromptSnapshotMessages(messages []map[string]any, snapshot PromptSnapshot) []map[string]any {
	promptMessages := snapshot.Messages()
	if len(promptMessages) == 0 {
		return messages
	}
	if len(messages) == 0 {
		return promptMessages
	}
	role, _ := messages[0]["role"].(string)
	if role == "system" {
		messages[0] = promptMessages[0]
	} else {
		messages = append([]map[string]any{promptMessages[0]}, messages...)
	}
	if len(promptMessages) == 1 {
		return messages
	}
	if len(messages) > 1 {
		secondRole, _ := messages[1]["role"].(string)
		secondContent, _ := messages[1]["content"].(string)
		expectedContent, _ := promptMessages[1]["content"].(string)
		if secondRole == "system" && secondContent == expectedContent {
			return messages
		}
		if secondRole == "system" && !strings.HasPrefix(secondContent, EarlierConversationSummaryPrefix) {
			messages[1] = promptMessages[1]
			return messages
		}
	}
	return append(messages[:1], append([]map[string]any{promptMessages[1]}, messages[1:]...)...)
}

type legacyRunSkillCall struct {
	ID        string
	Arguments string
}

func normalizeLegacyRunSkillHistory(messages []map[string]any) []map[string]any {
	normalized := make([]map[string]any, 0, len(messages))
	for index := 0; index < len(messages); index++ {
		message := messages[index]
		role, _ := message["role"].(string)
		if role != "assistant" {
			normalized = append(normalized, message)
			continue
		}

		calls := extractToolCallsFromMessageMap(message)
		legacyCalls := make([]legacyRunSkillCall, 0)
		remainingCalls := make([]any, 0, len(calls))
		legacyIDs := make(map[string]bool)
		for _, rawCall := range calls {
			id, name, arguments := toolCallIdentity(rawCall)
			if name != "run_skill" {
				remainingCalls = append(remainingCalls, rawCall)
				continue
			}
			legacyCalls = append(legacyCalls, legacyRunSkillCall{ID: id, Arguments: arguments})
			if id != "" {
				legacyIDs[id] = true
			}
		}
		if len(legacyCalls) == 0 {
			normalized = append(normalized, message)
			continue
		}

		end := index + 1
		legacyResults := make(map[string]string)
		ordinaryResults := make([]map[string]any, 0)
		for end < len(messages) {
			result := messages[end]
			resultRole, _ := result["role"].(string)
			if resultRole != "tool" {
				break
			}
			toolCallID, _ := result["tool_call_id"].(string)
			if legacyIDs[toolCallID] {
				legacyResults[toolCallID], _ = result["content"].(string)
			} else {
				ordinaryResults = append(ordinaryResults, result)
			}
			end++
		}

		normalized = append(normalized, legacyRunSkillEvidence(legacyCalls, legacyResults))
		if len(remainingCalls) > 0 {
			copyMessage := make(map[string]any, len(message))
			for key, value := range message {
				copyMessage[key] = value
			}
			copyMessage["tool_calls"] = remainingCalls
			normalized = append(normalized, copyMessage)
			normalized = append(normalized, ordinaryResults...)
		} else if content, _ := message["content"].(string); strings.TrimSpace(content) != "" {
			normalized = append(normalized, map[string]any{"role": "assistant", "content": content})
		}
		index = end - 1
	}
	return normalized
}

func toolCallIdentity(raw any) (id, name, arguments string) {
	switch call := raw.(type) {
	case ToolCall:
		return call.ID, call.Function.Name, call.Function.Arguments
	case map[string]any:
		id, _ = call["id"].(string)
		function, _ := call["function"].(map[string]any)
		name, _ = function["name"].(string)
		arguments, _ = function["arguments"].(string)
		return id, name, arguments
	default:
		return "", "", ""
	}
}

func legacyRunSkillEvidence(calls []legacyRunSkillCall, results map[string]string) map[string]any {
	parts := []string{"Deprecated skill activity from an earlier runtime version was removed from tool history before contacting the model."}
	for _, call := range calls {
		detail := "Requested legacy run_skill arguments: " + call.Arguments
		if result := strings.TrimSpace(results[call.ID]); result != "" {
			detail += "\nArchived result:\n" + result
		} else {
			detail += "\nNo completed result was recorded. If this skill is still needed, use the current Skills index and read_file to load its SKILL.md."
		}
		parts = append(parts, detail)
	}
	return map[string]any{"role": "assistant", "content": strings.Join(parts, "\n")}
}

// repairToolHistory keeps well-formed tool batches byte-for-byte so request
// prefixes stay stable across iterations and turns (prompt caching). Only
// history that providers would reject is folded into assistant text: legacy
// run_skill calls, batches whose results are missing or mismatched, and
// orphan tool results.
func repairToolHistory(messages []map[string]any) []map[string]any {
	if len(messages) == 0 {
		return messages
	}
	messages = normalizeLegacyRunSkillHistory(messages)

	nativeCalls := map[string]bool{}
	for _, message := range messages {
		if len(responseItemsFromMessage(message)) > 0 {
			for _, call := range messageToolCalls(message) {
				nativeCalls[call.ID] = true
			}
		}
	}
	repaired := make([]map[string]any, 0, len(messages))
	for i := 0; i < len(messages); i++ {
		message := messages[i]
		role, _ := message["role"].(string)
		if role == "assistant" && len(responseItemsFromMessage(message)) > 0 {
			repaired = append(repaired, message)
			continue
		}
		if role == "tool" {
			callID, _ := message["tool_call_id"].(string)
			if nativeCalls[callID] {
				repaired = append(repaired, message)
			} else {
				content, _ := message["content"].(string)
				repaired = append(repaired, map[string]any{"role": "assistant", "content": completedToolResultLead + "\n" + content})
			}
			continue
		}
		if role == "assistant" && len(extractToolCallsFromMessageMap(message)) > 0 {
			callIDs := map[string]bool{}
			for _, call := range messageToolCalls(message) {
				callIDs[call.ID] = true
			}
			// Results answering other calls are orphans, not part of this batch.
			end := i + 1
			for end < len(messages) {
				nextRole, _ := messages[end]["role"].(string)
				nextID, _ := messages[end]["tool_call_id"].(string)
				if nextRole != "tool" || !callIDs[nextID] {
					break
				}
				end++
			}
			if toolBatchComplete(message, messages[i+1:end]) {
				repaired = append(repaired, messages[i:end]...)
			} else {
				repaired = append(repaired, summarizeCompletedToolBatch(message, messages[i+1:end]))
			}
			i = end - 1
			continue
		}
		repaired = append(repaired, message)
	}
	return repaired
}

// toolBatchComplete reports whether every call has exactly one result and
// every result answers a call in the batch.
func toolBatchComplete(assistant map[string]any, results []map[string]any) bool {
	calls := messageToolCalls(assistant)
	if len(calls) == 0 || len(calls) != len(results) {
		return false
	}
	pending := make(map[string]bool, len(calls))
	for _, call := range calls {
		if call.ID == "" || pending[call.ID] {
			return false
		}
		pending[call.ID] = true
	}
	for _, result := range results {
		id, _ := result["tool_call_id"].(string)
		if !pending[id] {
			return false
		}
		delete(pending, id)
	}
	return true
}

func summarizeCompletedToolBatch(assistant map[string]any, results []map[string]any) map[string]any {
	parts := []string{CompletedToolActivityLead}
	if content, _ := assistant["content"].(string); strings.TrimSpace(content) != "" {
		parts = append(parts, "Assistant note: "+strings.TrimSpace(content))
	}
	if calls, err := json.Marshal(assistant["tool_calls"]); err == nil {
		parts = append(parts, "Calls: "+string(calls))
	}
	for _, result := range results {
		id, _ := result["tool_call_id"].(string)
		content, _ := result["content"].(string)
		parts = append(parts, fmt.Sprintf("Result %s:\n%s", id, content))
	}
	return map[string]any{"role": "assistant", "content": strings.Join(parts, "\n")}
}

func extractToolCallsFromMessageMap(message map[string]any) []any {
	raw, ok := message["tool_calls"]
	if !ok || raw == nil {
		return nil
	}
	calls, ok := raw.([]any)
	if ok {
		return calls
	}
	if typed, ok := raw.([]ToolCall); ok && len(typed) > 0 {
		calls := make([]any, len(typed))
		for i, call := range typed {
			calls[i] = call
		}
		return calls
	}
	return nil
}
