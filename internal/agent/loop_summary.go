package agent

import (
	"bqagent/internal/turn"
	"context"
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

func (a *Agent) stageBoundaryReason(iteration int, explorationCtx context.Context) string {
	if a.stageConfig.MaxIterations > 0 && iteration >= a.stageConfig.MaxIterations {
		return fmt.Sprintf("stage iteration budget reached (%d)", a.stageConfig.MaxIterations)
	}
	if explorationCtx.Err() != nil && a.stageConfig.Timeout > 0 {
		return "stage time budget reached"
	}
	return ""
}

func (a *Agent) finishStageCheckpoint(ctx context.Context, messages []map[string]any, reason string, iterations int) (string, []map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return "", messages, err
	}
	if state := turnRun(ctx); state == nil || state.outcome.Status == turn.Completed {
		setTurnStop(ctx, turn.BudgetLimited, reason)
	}
	a.writeStageProgress(fmt.Sprintf("Preparing stage summary after %d iterations", iterations))
	stopInstruction := map[string]any{
		"role":    "developer",
		"content": fmt.Sprintf("The current interactive analysis stage must stop now because %s. Based only on the work and tool results above, provide a concise checkpoint with exactly these sections: 已发现, 未完成, 建议下一步. State that the user can reply ‘继续’ to resume from this session. Do not call tools.", reason),
	}
	request, _, budgetErr := a.buildRequestMessagesWithTail(ctx, messages, nil, ChatCompletionOptions{}, []map[string]any{stopInstruction})
	if budgetErr != nil {
		return "", messages, budgetErr
	}
	if recordErr := a.recordRequestTaskContext(messages, request); recordErr != nil {
		return "", messages, recordErr
	}
	// The stop instruction applies only to this checkpoint request.
	messages = request[:len(request)-1]
	if err := ctx.Err(); err != nil {
		return "", messages, err
	}
	message, summaryErr := a.client.CreateChatCompletion(context.WithValue(ctx, modelPurposeKey{}, "checkpoint"), a.model, request, nil)
	if err := ctx.Err(); err != nil {
		return "", messages, err
	}
	summary := strings.TrimSpace(message.FinalContent())
	if summaryErr != nil || summary == "" {
		if err := ctx.Err(); err != nil {
			return "", messages, err
		}
		summary = fmt.Sprintf("阶段已暂停（%s）。\n\n已发现\n- 已完成 %d 轮探索，相关工具结果已保留在当前会话中。\n\n未完成\n- 仍需基于现有结果继续分析。\n\n建议下一步\n- 回复“继续”，我会沿用当前 session 和已保存的上下文继续。", reason, iterations)
	}
	if err := ctx.Err(); err != nil {
		return "", messages, err
	}
	reply, messages, err := a.finishWithText(ctx, messages, summary)
	if err != nil {
		return "", messages, err
	}
	a.writeStageProgress("Stage summary completed; waiting for confirmation to continue")
	return reply, messages, nil
}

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
	client, ok := a.client.(chatCompletionOptionsClient)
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
	response, err := client.CreateChatCompletionWithOptions(context.WithValue(ctx, modelPurposeKey{}, "summary"), model, promptMessages, nil, ChatCompletionOptions{})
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
