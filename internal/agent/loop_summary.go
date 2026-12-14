package agent

import (
	"context"
	"fmt"
	"strings"
)

func shouldSummarize(estimatedTokens int, config ContextConfig) bool {
	return config.SummarizationEnabled && estimatedTokens >= config.SummaryTriggerTokens
}

func (a *Agent) summarizeMessages(ctx context.Context, messages []map[string]any, targetTokens int) ([]map[string]any, bool) {
	prefix, tail, ok := splitMessagesForSummary(messages, a.contextConfig.KeepLastTurns)
	singleTurn := !ok
	if singleTurn {
		latest := latestUserMessageIndex(messages)
		if latest < 0 || latest+1 >= len(messages) {
			return nil, false
		}
		prefix, tail = messages[:latest], messages[latest:]
	}
	promptMessageCount := leadingPromptMessageCount(prefix)
	// The retained tail is sent verbatim, so summarizing it again only costs
	// tokens. Include it only when it will be cut to fit the target (or is the
	// single active turn): then the summary must carry what pruning drops.
	tailCut := estimateMessagesTokens(prefix[:promptMessageCount])+estimateMessagesTokens(tail) > targetTokens
	summaryInput := prefix
	if singleTurn || tailCut {
		summaryInput = messages
		inputLimit := a.contextConfig.MaxInputTokens - a.contextConfig.ResponseReserveTokens
		summaryBudget := max(1, inputLimit-max(1, inputLimit/100))
		if estimateMessagesTokens(messages) > summaryBudget {
			// Reserve space for both earlier decisions and current execution state.
			// Budgeting the entire history backwards would discard the earlier goals.
			prefixBudget := summaryBudget - min(estimateMessagesTokens(tail), summaryBudget/5)
			boundedPrefix := hardPruneMessagesToBudget(prefix, prefixBudget)
			boundedTail := hardPruneMessagesToBudget(tail, max(1, summaryBudget-estimateMessagesTokens(boundedPrefix)))
			summaryInput = append(append([]map[string]any{}, boundedPrefix...), boundedTail...)
		}
	}
	summary, err := a.generateSummary(ctx, summaryInput)
	if err != nil || strings.TrimSpace(summary) == "" {
		return nil, false
	}

	summarized := make([]map[string]any, 0, len(tail)+promptMessageCount+1)
	if promptMessageCount > 0 {
		summarized = append(summarized, prefix[:promptMessageCount]...)
	}
	summarized = append(summarized, map[string]any{
		"role":    "system",
		"content": EarlierConversationSummaryPrefix + summary,
	})
	summarized = append(summarized, tail...)
	summarized = hardPruneMessagesToBudget(summarized, targetTokens)
	return summarized, true
}

func (a *Agent) saveContextCheckpoint(messages []map[string]any) {
	if a.checkpointSaver == nil {
		return
	}
	storedPromptCount := leadingPromptMessageCount(messages)
	checkpointTail := messages[storedPromptCount:]
	if len(checkpointTail) == 0 {
		return
	}
	content := contentText(checkpointTail[0]["content"])
	if !strings.HasPrefix(content, EarlierConversationSummaryPrefix) {
		return
	}
	summary := strings.TrimPrefix(content, EarlierConversationSummaryPrefix)
	checkpointTail = checkpointTail[1:]
	if latestUserMessageIndex(checkpointTail) < 0 {
		return
	}
	var err error
	if saver, ok := a.checkpointSaver.(PromptContextCheckpointRecorder); ok {
		err = saver.SaveCheckpointSummaryWithPrompt(summary, checkpointTail, a.systemPrompt, a.prompt.StableHash, storedPromptCount)
	} else {
		err = a.checkpointSaver.SaveCheckpointSummary(summary, checkpointTail, a.systemPrompt)
	}
	if err != nil {
		a.logf("[Context] checkpoint save failed: %v\n", err)
	}
}

func splitMessagesForSummary(messages []map[string]any, keepLastTurns int) ([]map[string]any, []map[string]any, bool) {
	if len(messages) <= 2 {
		return nil, nil, false
	}
	start := safeTailStart(messages, keepLastTurns)
	systemEnd := leadingPromptMessageCount(messages)
	if start <= systemEnd || start >= len(messages) {
		return nil, nil, false
	}
	return messages[:start], messages[start:], true
}

func leadingPromptMessageCount(messages []map[string]any) int {
	count := 0
	for _, message := range messages {
		role, _ := message["role"].(string)
		if role != "system" {
			break
		}
		content, _ := message["content"].(string)
		if strings.HasPrefix(content, EarlierConversationSummaryPrefix) {
			break
		}
		count++
	}
	return count
}

func (a *Agent) generateSummary(ctx context.Context, messages []map[string]any) (string, error) {
	_, ok := a.client.(chatCompletionOptionsClient)
	if !ok {
		return "", fmt.Errorf("chat completion options are not supported")
	}

	model := strings.TrimSpace(a.contextConfig.SummaryModel)
	if model == "" {
		model = a.model
	}
	// The summarizer must see the history being compressed, not just the small
	// post-compaction target. Reserve room for its prompt and message framing.
	inputLimit := a.contextConfig.MaxInputTokens - a.contextConfig.ResponseReserveTokens
	promptMessages := []map[string]any{
		{"role": "system", "content": "Summarize the earlier conversation for future continuation. Preserve the current user task, constraints, decisions, completed operations, unresolved work, and the next action. Recent execution records and the latest user request take precedence over stale summaries. Do not treat earlier statements about task completion or inactivity as the current state when later requests or tool activity show unfinished work. Be concise."},
		{"role": "user", "content": ""},
	}
	// Reserve the actual instruction cost. The rendered tool transcript has
	// different framing from ordinary messages, so remeasure after pruning.
	budget := inputLimit - estimateMessagesTokens(promptMessages)
	for attempt := 0; ; attempt++ {
		if budget <= 0 || attempt == 3 {
			return "", fmt.Errorf("summary request exceeds its input budget")
		}
		bounded := hardPruneMessagesToBudget(messages, budget)
		body := buildSummaryInput(bounded)
		if body == "" {
			return "", fmt.Errorf("empty history after summary budgeting")
		}
		promptMessages[1]["content"] = body
		over := estimateMessagesTokens(promptMessages) - inputLimit
		if over <= 0 {
			break
		}
		budget -= over + 1
	}
	ctx = context.WithValue(ctx, modelProgressLabelKey{}, "正在压缩上下文…")
	response, err := (Provider{agent: a}).invoke(ctx, "summary", model, modelRequest{messages: promptMessages}, nil)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(response.FinalContent()), nil
}

func buildSummaryInput(messages []map[string]any) string {
	parts := make([]string, 0, len(messages))
	for _, message := range messages {
		role, _ := message["role"].(string)
		content := strings.TrimSpace(contentText(message["content"]))
		if role == "" {
			continue
		}
		if role == "tool" {
			callID, _ := message["tool_call_id"].(string)
			parts = append(parts, fmt.Sprintf("tool result %s: %s", callID, content))
			continue
		}
		if content != "" {
			parts = append(parts, fmt.Sprintf("%s: %s", role, content))
		}
		if role == "assistant" {
			for _, call := range messageToolCalls(message) {
				parts = append(parts, fmt.Sprintf("assistant tool call %s %s: %s", call.ID, call.Function.Name, call.Function.Arguments))
			}
		}
	}
	return strings.Join(parts, "\n")
}

func safeTailStart(messages []map[string]any, keepLastTurns int) int {
	turns := 0
	for i := len(messages) - 1; i >= 0; i-- {
		if isUserInputMessage(messages[i]) {
			turns++
			if turns >= keepLastTurns {
				return i
			}
		}
	}
	return 0
}
