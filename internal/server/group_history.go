package server

import (
	"encoding/json"
	"strings"

	"bqagent/internal/agent"
	"bqagent/internal/session"
)

func sharedGroupContext(messages []map[string]any, replies []groupVisibleReply) string {
	var lines []string
	pending := map[string]string{}
	appendResult := func(participant, result string) {
		text, failed := groupHistoryResult(participant, result)
		prefix := "@" + participant
		if failed {
			prefix += " failed"
		}
		lines = append(lines, prefix+": "+text)
	}
	for _, message := range messages {
		if agent.IsToolImagesMessage(message) {
			continue
		}
		role, _ := message["role"].(string)
		content := conversationMessageText(message["content"])
		if role == "assistant" {
			for _, call := range historyToolCalls(message) {
				if call.Function.Name != groupConsultTool {
					continue
				}
				var args struct {
					Participant string `json:"participant"`
				}
				if json.Unmarshal([]byte(call.Function.Arguments), &args) == nil && call.ID != "" && strings.TrimSpace(args.Participant) != "" {
					pending[call.ID] = strings.TrimSpace(args.Participant)
				}
			}
			if note, activity, ok := agent.ParseCompletedToolActivity(content); ok {
				for _, tool := range activity {
					participant, _ := tool.Arguments["participant"].(string)
					if tool.Name == groupConsultTool && participant != "" {
						appendResult(participant, tool.Result)
					}
				}
				content = note
			}
		}
		if role == "tool" {
			callID, _ := message["tool_call_id"].(string)
			if participant := pending[callID]; participant != "" {
				appendResult(participant, content)
				delete(pending, callID)
			}
			continue
		}
		if strings.TrimSpace(content) == "" {
			continue
		}
		switch role {
		case "user":
			lines = append(lines, "user: "+content)
		case "assistant":
			lines = append(lines, "@bqagent: "+content)
		case "system":
			if strings.HasPrefix(content, agent.EarlierConversationSummaryPrefix) {
				lines = append(lines, "shared summary: "+strings.TrimPrefix(content, agent.EarlierConversationSummaryPrefix))
			}
		}
	}
	for _, reply := range replies {
		prefix := "@" + reply.Participant + ": "
		if reply.Failed {
			prefix = "@" + reply.Participant + " failed: "
		}
		lines = append(lines, prefix+reply.Content)
	}
	result := strings.Join(lines, "\n\n")
	runes := []rune(result)
	const maxRunes = 48 * 1024
	if len(runes) > maxRunes {
		result = "[earlier shared context omitted]\n" + string(runes[len(runes)-maxRunes:])
	}
	return result
}

func recordSyntheticGroupConsult(conversationMessages *[]map[string]any, savedSession *session.Session, callID, participant, result string) error {
	arguments, _ := json.Marshal(map[string]string{"participant": participant, "task": "Explicit user mention"})
	assistantMessage := agent.AssistantMessage{Role: "assistant", ToolCalls: []agent.ToolCall{{
		ID: callID, Type: "function", Function: agent.FunctionCall{Name: groupConsultTool, Arguments: string(arguments)},
	}}}.RequestMessage()
	toolMessage := map[string]any{"role": "tool", "tool_call_id": callID, "content": result}
	if err := savedSession.RecordMessages(assistantMessage, toolMessage); err != nil {
		return err
	}
	*conversationMessages = append(*conversationMessages, assistantMessage, toolMessage)
	return nil
}
