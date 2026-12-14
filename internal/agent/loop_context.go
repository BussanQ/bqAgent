package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"bqagent/internal/tools"
	apptrace "bqagent/internal/trace"
)

func DefaultContextConfig() ContextConfig {
	return ContextConfig{
		Enabled:                   true,
		MaxInputTokens:            DefaultContextMaxInputTokens,
		ResponseReserveTokens:     DefaultContextResponseReserveTokens,
		CompressionTriggerPercent: DefaultContextCompressionPercent,
		TargetInputTokens:         DefaultContextTargetInputTokens,
		KeepLastTurns:             DefaultContextKeepLastTurns,
		ExactCountTriggerPercent:  DefaultExactCountTriggerPercent,
		SummarizationEnabled:      true,
	}
}

// BoundWorkingMessages creates a request-safe working snapshot without calling
// the model. Server paths use it for turns handled by external agents or command
// shortcuts that do not pass through runConversation's context manager.
func BoundWorkingMessages(messages []map[string]any, config ContextConfig) []map[string]any {
	config = normalizeContextConfig(config)
	working := repairToolHistory(duplicateMessages(messages))
	if !config.Enabled || estimateMessagesTokens(working) < config.CompressionTriggerTokens {
		return working
	}
	working = pruneMessagesToBudget(working, config)
	return hardPruneMessagesToBudget(working, config.TargetInputTokens)
}

func normalizeContextConfig(config ContextConfig) ContextConfig {
	if config.MaxInputTokens <= 0 {
		config.MaxInputTokens = DefaultContextMaxInputTokens
	}
	if config.ResponseReserveTokens < 0 {
		config.ResponseReserveTokens = 0
	}
	if config.ResponseReserveTokens >= config.MaxInputTokens {
		config.ResponseReserveTokens = config.MaxInputTokens / 4
	}
	if config.TargetInputTokens <= 0 || config.TargetInputTokens >= config.MaxInputTokens {
		config.TargetInputTokens = config.MaxInputTokens - config.ResponseReserveTokens
	}
	if config.TargetInputTokens <= 0 {
		config.TargetInputTokens = config.MaxInputTokens
	}
	if config.CompressionTriggerPercent <= 0 || config.CompressionTriggerPercent > 100 {
		config.CompressionTriggerPercent = DefaultContextCompressionPercent
	}
	if config.CompressionTriggerTokens <= 0 {
		// Apply the percentage to the whole context budget, not to the input
		// budget after reserving output tokens. Avoid overflowing int.
		config.CompressionTriggerTokens = (config.MaxInputTokens/100)*config.CompressionTriggerPercent + config.MaxInputTokens%100*config.CompressionTriggerPercent/100
	}
	inputLimit := config.MaxInputTokens - config.ResponseReserveTokens
	config.CompressionTriggerTokens = min(config.CompressionTriggerTokens, inputLimit)
	config.TargetInputTokens = min(config.TargetInputTokens, config.CompressionTriggerTokens)
	if config.KeepLastTurns < 0 {
		config.KeepLastTurns = DefaultContextKeepLastTurns
	}
	if config.ExactCountTriggerPercent <= 0 || config.ExactCountTriggerPercent > 100 {
		config.ExactCountTriggerPercent = DefaultExactCountTriggerPercent
	}
	if config.SummaryTriggerTokens <= 0 {
		config.SummaryTriggerTokens = config.CompressionTriggerTokens
	}
	return config
}

type protectedMessageKey struct{}

// protectedMessages returns the messages (task snapshot, checkpoint
// instruction) whose tokens are reserved as fixed request overhead while the
// rest of the conversation is budgeted. They are never persisted in history.
func protectedMessages(ctx context.Context) []map[string]any {
	messages, _ := ctx.Value(protectedMessageKey{}).([]map[string]any)
	return messages
}

// The rejected draft is optional when space is tight. Only the repair
// request sees the review. Keep it out of history and checkpoints.
func (a *Agent) buildTurnRequest(ctx context.Context, messages []map[string]any, defs []tools.Definition, opts ChatCompletionOptions, review []map[string]any) (request, history []map[string]any, err error) {
	// Try the draft only on the uncompressed path. Even a successful
	// compaction can summarize real history and publish a checkpoint.
	if len(review) == 2 && a.contextConfig.Enabled {
		candidate := repairToolHistory(duplicateMessages(messages))
		if header, state := a.taskContextParts(ctx); header != "" {
			pending, found := pendingTaskContext(messages, header, state)
			if !found {
				pending = map[string]any{"role": "developer", "content": header + state}
			}
			if pending != nil {
				candidate = append(candidate, pending)
			}
		}
		request = append(candidate, review...)
		m := a.measureRequestTokens(ctx, request, defs, opts, false)
		if m.tokens < a.contextConfig.CompressionTriggerTokens {
			a.logContextBudget(ctx, len(messages), len(request), len(request), m, false, false)
			return request, request[:len(candidate):len(candidate)], nil
		}
		review = review[1:]
	}
	request, _, err = a.buildRequestMessagesWithTail(ctx, messages, defs, opts, review)
	if err != nil {
		return nil, nil, err
	}
	n := len(request) - len(review)
	return request, request[:n:n], nil
}

// buildRequestMessagesChecked keeps previously sent task context in history so
// the request prefix stays stable. Unchanged context stays at its original
// position; a task state change appends a state-only update and an instruction
// change appends a full snapshot. Compaction drops them all and protects the
// complete current snapshot as the final message, never clipped. If fixed
// prompt, tools and snapshot alone exceed the provider input limit, it returns
// an error instead of sending an oversized request.
func (a *Agent) buildRequestMessagesChecked(ctx context.Context, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (request []map[string]any, compacted []map[string]any, err error) {
	return a.buildRequestMessagesWithTail(ctx, messages, definitions, options, nil)
}

// buildRequestMessagesWithTail additionally reserves budget for tail messages
// (e.g. the checkpoint instruction) and always appends them last, after any
// task context.
func (a *Agent) buildRequestMessagesWithTail(ctx context.Context, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, tail []map[string]any) (request []map[string]any, compacted []map[string]any, err error) {
	rawCount := len(messages)
	sanitized := repairToolHistory(duplicateMessages(messages))
	var protected []map[string]any
	if header, state := a.taskContextParts(ctx); header != "" {
		text := header + state
		if pending, found := pendingTaskContext(messages, header, state); found {
			candidate := append([]map[string]any{}, sanitized...)
			if pending != nil {
				candidate = append(candidate, pending)
			}
			candidate = append(candidate, tail...)
			if !a.contextConfig.Enabled {
				return candidate, nil, nil
			}
			measurement := a.measureRequestTokens(ctx, candidate, definitions, options, false)
			limit := a.contextConfig.MaxInputTokens - a.contextConfig.ResponseReserveTokens
			if measurement.tokens < a.contextConfig.CompressionTriggerTokens && measurement.tokens <= limit {
				a.logContextBudget(ctx, len(messages), len(candidate), len(candidate), measurement, false, false)
				return candidate, nil, nil
			}
			// Compaction already changes the prefix. Drop earlier snapshots and
			// updates, and reserve the complete current snapshot below, outside
			// the prunable history.
			messages = sanitized[:0]
			for _, message := range sanitized {
				if !isTaskContextMessage(message) {
					messages = append(messages, message)
				}
			}
			sanitized = messages
			defer func() {
				if err == nil && compacted == nil {
					compacted = messages
				}
			}()
		}
		protected = append(protected, map[string]any{"role": "developer", "content": text})
	}
	protected = append(protected, tail...)
	if !a.contextConfig.Enabled {
		return append(sanitized, protected...), nil, nil
	}
	limit := a.contextConfig.MaxInputTokens - a.contextConfig.ResponseReserveTokens
	protectedCtx := context.WithValue(ctx, protectedMessageKey{}, protected)
	fixed := sanitized[:leadingPromptMessageCount(sanitized)]
	// The limit check uses the same measurement authority as compaction (the
	// provider's count once the estimate nears the trigger, else the local
	// estimate), so it adds no extra network count for small requests.
	if len(protected) > 0 {
		if m := a.measureRequestTokens(protectedCtx, fixed, definitions, options, false); m.tokens > limit {
			return nil, nil, fmt.Errorf("context budget too small: fixed prompt, tools and protected messages need about %d tokens (%s), above the %d-token request limit; raise the context limit or shorten the task record", m.tokens, m.source, limit)
		}
	}
	var measurement requestTokenMeasurement
	request, compacted, measurement = a.budgetSanitized(protectedCtx, sanitized, rawCount, definitions, options)
	if latestUserMessageIndex(sanitized) >= 0 && latestUserMessageIndex(request) < 0 {
		return nil, nil, fmt.Errorf("context compaction lost the latest user request; refusing to send a prompt-only request")
	}
	if measurement.tokens > limit {
		return nil, nil, fmt.Errorf("context budget too small: request still needs about %d tokens (%s) after compaction, above the %d-token request limit; protected messages and latest input cannot be reduced further", measurement.tokens, measurement.source, limit)
	}
	if compacted != nil {
		a.saveContextCheckpoint(compacted)
	}
	return append(append([]map[string]any{}, request...), protected...), compacted, nil
}

func (a *Agent) buildBudgetedRequestMessages(ctx context.Context, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (request []map[string]any, compacted []map[string]any, measurement requestTokenMeasurement) {
	return a.budgetSanitized(ctx, repairToolHistory(duplicateMessages(messages)), len(messages), definitions, options)
}

func (a *Agent) budgetSanitized(ctx context.Context, sanitized []map[string]any, rawCount int, definitions []tools.Definition, options ChatCompletionOptions) (request []map[string]any, compacted []map[string]any, measurement requestTokenMeasurement) {
	if !a.contextConfig.Enabled {
		return sanitized, nil, requestTokenMeasurement{}
	}

	measurement = a.measureRequestTokens(ctx, sanitized, definitions, options, false)
	if measurement.tokens < a.contextConfig.CompressionTriggerTokens {
		a.logContextBudget(ctx, rawCount, len(sanitized), len(sanitized), measurement, false, false)
		return sanitized, nil, measurement
	}

	// Pruning uses local message estimates, so subtract only overhead measured
	// with that same estimator. Provider usage differences are not fixed overhead.
	messageTarget := messageBudgetForRequest(protectedMessages(ctx), definitions, options, a.contextConfig.TargetInputTokens)
	pruned := pruneMessagesToBudget(sanitized, a.contextConfig)
	pruned = hardPruneMessagesToBudget(pruned, messageTarget)
	if !a.contextConfig.SummarizationEnabled || !shouldSummarize(measurement.tokens, a.contextConfig) {
		pruned, prunedMeasurement := a.finalizeRequestBudget(ctx, pruned, definitions, options, measurement.exact)
		a.logContextBudget(ctx, rawCount, len(sanitized), len(pruned), prunedMeasurement, true, false)
		return pruned, pruned, prunedMeasurement
	}

	a.writeProgress("正在压缩上下文…")
	summarized, ok := a.summarizeMessages(ctx, sanitized, messageTarget)
	if !ok {
		pruned, prunedMeasurement := a.finalizeRequestBudget(ctx, pruned, definitions, options, measurement.exact)
		a.logContextBudget(ctx, rawCount, len(sanitized), len(pruned), prunedMeasurement, true, false)
		a.writeProgress("上下文已裁剪，继续处理")
		return pruned, pruned, prunedMeasurement
	}
	summarized, summaryMeasurement := a.finalizeRequestBudget(ctx, summarized, definitions, options, measurement.exact)
	a.writeProgress(fmt.Sprintf("上下文已压缩（输入约 %d tokens）", summaryMeasurement.tokens))
	a.logContextBudget(ctx, rawCount, len(sanitized), len(summarized), summaryMeasurement, true, true)
	return summarized, summarized, summaryMeasurement
}

func (a *Agent) finalizeRequestBudget(ctx context.Context, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, forceExact bool) ([]map[string]any, requestTokenMeasurement) {
	measurement := a.measureRequestTokens(ctx, messages, definitions, options, forceExact)
	for range 3 {
		if measurement.tokens <= a.contextConfig.TargetInputTokens {
			break
		}
		// Convert the whole request target to the local estimator's scale rather
		// than subtracting provider-token overage from locally estimated tokens.
		visible := estimateVisibleRequestTokens(messages, definitions, options) + estimateMessagesTokens(protectedMessages(ctx))
		localTarget := int(float64(visible) * float64(a.contextConfig.TargetInputTokens) / float64(measurement.tokens))
		localTarget -= maxInt(1, localTarget/100)
		messageTarget := messageBudgetForRequest(protectedMessages(ctx), definitions, options, localTarget)
		adjusted := hardPruneMessagesToBudget(messages, messageTarget)
		if estimateMessagesTokens(adjusted) >= estimateMessagesTokens(messages) {
			break
		}
		messages = adjusted
		measurement = a.measureRequestTokens(ctx, messages, definitions, options, forceExact || measurement.exact)
	}
	return messages, measurement
}

func messageBudgetForRequest(protected []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, targetTokens int) int {
	return maxInt(1, targetTokens-estimateVisibleRequestTokens(protected, definitions, options))
}

func (a *Agent) measureRequestTokens(ctx context.Context, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, forceExact bool) requestTokenMeasurement {
	// A protected message (the task snapshot) is part of the request: count it
	// before any usage-based calibration so it is never counted twice.
	if protected := protectedMessages(ctx); len(protected) > 0 {
		messages = append(append([]map[string]any{}, messages...), protected...)
	}
	estimated, source := a.estimateRequestTokens(messages, definitions, options)
	measurement := requestTokenMeasurement{tokens: estimated, source: source}
	trigger := a.contextConfig.CompressionTriggerTokens * a.contextConfig.ExactCountTriggerPercent / 100
	if !forceExact && estimated < trigger {
		return measurement
	}

	counter, ok := a.client.(InputTokenCounter)
	if !ok {
		return measurement
	}
	count, err := counter.CountInputTokens(ctx, a.model, messages, definitions, options)
	if err != nil {
		var disabled errTokenCountEndpointDisabled
		if errors.As(err, &disabled) || !errors.Is(err, ErrInputTokenCountUnsupported) {
			a.logf("[Context] exact token count failed; using %s: %v\n", source, err)
		}
		return measurement
	}
	if count.Tokens <= 0 {
		return measurement
	}
	measurement.tokens = count.Tokens
	measurement.source = "provider"
	measurement.exact = count.Exact
	return measurement
}

func (a *Agent) estimateRequestTokens(messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (int, string) {
	a.contextUsageMu.Lock()
	baseline := a.promptUsage
	a.contextUsageMu.Unlock()
	if baseline.promptTokens > 0 && baseline.model == a.model && baseline.apiType == a.apiType && len(messages) >= len(baseline.messageHashes) &&
		baseline.requestShapeHash == requestShapeHash(definitions, options) && matchesMessagePrefix(messages, baseline.messageHashes) {
		return baseline.promptTokens + estimateMessagesTokens(messages[len(baseline.messageHashes):]), "usage+estimate"
	}
	return estimateVisibleRequestTokens(messages, definitions, options), "estimate"
}

func (a *Agent) rememberServerPromptUsage(messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, promptTokens int) {
	if promptTokens <= 0 {
		return
	}
	a.contextUsageMu.Lock()
	a.promptUsage = promptUsageBaseline{model: a.model, apiType: a.apiType,
		messageHashes:    hashMessages(messages),
		requestShapeHash: requestShapeHash(definitions, options),
		promptTokens:     promptTokens,
	}
	a.contextUsageMu.Unlock()
}

func estimateVisibleRequestTokens(messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) int {
	total := estimateMessagesTokens(messages)
	if len(definitions) > 0 {
		if encoded, err := json.Marshal(definitions); err == nil {
			total += estimateTextTokens(string(encoded))
		}
	}
	if len(options.ResponseFormat) > 0 {
		if encoded, err := json.Marshal(options.ResponseFormat); err == nil {
			total += estimateTextTokens(string(encoded))
		}
	}
	return total
}

func requestShapeHash(definitions []tools.Definition, options ChatCompletionOptions) string {
	return apptrace.HashJSON(struct {
		Definitions    []tools.Definition
		ResponseFormat map[string]any
		Reasoning      ReasoningEffort
		DisableTools   bool
		Tier           string
	}{definitions, options.ResponseFormat, options.ReasoningEffort, options.DisableTools, options.ServiceTier})
}

func hashMessages(messages []map[string]any) []string {
	hashes := make([]string, len(messages))
	for index, message := range messages {
		hashes[index] = apptrace.HashJSON(message)
	}
	return hashes
}

func matchesMessagePrefix(values []map[string]any, prefix []string) bool {
	if len(values) < len(prefix) {
		return false
	}
	for index := range prefix {
		if apptrace.HashJSON(values[index]) != prefix[index] {
			return false
		}
	}
	return true
}

func pruneMessagesToBudget(messages []map[string]any, config ContextConfig) []map[string]any {
	if len(messages) <= 1 {
		return messages
	}

	systemEnd := leadingPromptMessageCount(messages)
	if systemEnd >= len(messages) {
		return messages
	}

	start := safeTailStart(messages, config.KeepLastTurns)
	if start < systemEnd {
		start = systemEnd
	}

	pruned := append([]map[string]any{}, messages[:systemEnd]...)
	pruned = append(pruned, messages[start:]...)
	return pruned
}

func latestUserMessageIndex(messages []map[string]any) int {
	for index := len(messages) - 1; index >= 0; index-- {
		if isUserInputMessage(messages[index]) {
			return index
		}
	}
	return -1
}

// hardPruneMessagesToBudget keeps the prompt and latest input even when they
// exceed the soft target. The checked request builder enforces the hard limit.
// Tool calls and their results are kept or dropped together.
func hardPruneMessagesToBudget(messages []map[string]any, targetTokens int) []map[string]any {
	if targetTokens <= 0 || len(messages) == 0 {
		return messages
	}
	// Costs belong to this immutable, normalized slice only. Clipped rows
	// get fresh estimates. Never reuse costs across changed inputs or turns.
	costs := make([]int, len(messages)+1)
	for i := range messages {
		costs[i+1] = costs[i] + estimateMessagesTokens(messages[i:i+1])
	}
	if costs[len(messages)] <= targetTokens {
		return messages
	}

	protectedEnd := 0
	result := make([]map[string]any, 0, len(messages))
	remaining := targetTokens
	latestUserIndex := latestUserMessageIndex(messages)
	var reservedUser []map[string]any
	reservedUserTokens := 0
	if latestUserIndex >= 0 {
		userBudget := targetTokens * 3 / 4
		if userBudget < 1 {
			userBudget = 1
		}
		original := messages[latestUserIndex : latestUserIndex+1]
		// Explicit file tasks keep the original request, including format and
		// constraints in the middle that neither truncation nor a summary preserves.
		if len(requestedOutputPaths(contentText(original[0]["content"]))) > 0 {
			reservedUser = duplicateMessages(original)
		} else {
			reservedUser = truncateMessageGroupToBudget(original, userBudget)
		}
		if len(reservedUser) == 0 {
			// A tiny target must never erase the task. Let the caller reject an
			// impossible hard limit instead of silently sending only instructions.
			reservedUser = duplicateMessages(messages[latestUserIndex : latestUserIndex+1])
		}
		reservedUserTokens = estimateMessagesTokens(reservedUser)
	}
	protectedEnd = leadingPromptMessageCount(messages)
	if protectedEnd > 0 {
		result = append(result, messages[:protectedEnd]...)
		remaining -= costs[protectedEnd]
	}
	if protectedEnd < len(messages) {
		if content, _ := messages[protectedEnd]["content"].(string); strings.HasPrefix(content, EarlierConversationSummaryPrefix) {
			summaryBudget := remaining - reservedUserTokens
			if summaryBudget > 0 {
				clippedSummary := truncateMessageGroupToBudget(messages[protectedEnd:protectedEnd+1], summaryBudget)
				result = append(result, clippedSummary...)
				remaining -= estimateMessagesTokens(clippedSummary)
			}
			protectedEnd++
		}
	}
	if remaining < reservedUserTokens || remaining <= 0 || protectedEnd >= len(messages) {
		return append(result, reservedUser...)
	}

	groups := messageTailGroups(messages, protectedEnd)
	selected := make([]messageGroup, 0, len(groups))
	latestUserGroup := -1
	for index, group := range groups {
		if group.start == latestUserIndex {
			latestUserGroup = index
			break
		}
	}
	for index := len(groups) - 1; index >= 0; index-- {
		group := groups[index]
		groupMessages := group.messages
		if index == latestUserGroup && len(reservedUser) > 0 {
			groupMessages = reservedUser
		}
		available := remaining
		if latestUserGroup >= 0 && index > latestUserGroup {
			available -= reservedUserTokens
		}
		if available <= 0 {
			continue
		}
		cost := costs[group.start+len(group.messages)] - costs[group.start]
		if index == latestUserGroup && len(reservedUser) > 0 {
			cost = reservedUserTokens
		}
		if cost > available {
			if index > latestUserGroup || (latestUserGroup < 0 && len(selected) == 0) {
				clipped := truncateMessageGroupToBudget(groupMessages, available)
				if len(clipped) > 0 {
					selected = append(selected, messageGroup{start: group.start, messages: clipped})
					remaining -= estimateMessagesTokens(clipped)
				}
				continue
			}
			break
		}
		selected = append(selected, messageGroup{start: group.start, messages: groupMessages})
		remaining -= cost
	}
	for index := len(selected) - 1; index >= 0; index-- {
		result = append(result, selected[index].messages...)
	}
	return result
}

type messageGroup struct {
	start    int
	messages []map[string]any
}

func messageTailGroups(messages []map[string]any, start int) []messageGroup {
	groups := make([]messageGroup, 0, len(messages)-start)
	for index := start; index < len(messages); {
		end := index + 1
		role, _ := messages[index]["role"].(string)
		if role == "assistant" && len(extractToolCallsFromMessageMap(messages[index])) > 0 {
			for end < len(messages) {
				nextRole, _ := messages[end]["role"].(string)
				if nextRole != "tool" {
					break
				}
				end++
			}
			// Images read by the batch belong to it; keep them together.
			if end < len(messages) && IsToolImagesMessage(messages[end]) {
				end++
			}
		}
		groups = append(groups, messageGroup{start: index, messages: messages[index:end]})
		index = end
	}
	return groups
}

func truncateMessageGroupToBudget(group []map[string]any, budgetTokens int) []map[string]any {
	cloned := duplicateMessages(group)
	for _, message := range cloned {
		if parts, ok := message["content"].([]any); ok {
			message["content"] = cloneContentParts(parts)
		}
	}
	if budgetTokens <= 0 {
		return nil
	}
	for estimateMessagesTokens(cloned) > budgetTokens {
		if dropOldestImagePart(cloned) {
			continue
		}
		var largestContainer map[string]any
		largestKey, largestContent := "", ""
		for _, message := range cloned {
			if len(responseItemsFromMessage(message)) > 0 {
				continue
			}
			if content, ok := message["content"].(string); ok && len(content) > len(largestContent) {
				largestContainer, largestKey, largestContent = message, "content", content
			}
			if parts, ok := message["content"].([]any); ok {
				for _, raw := range parts {
					part, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					if text, ok := part["text"].(string); ok && len(text) > len(largestContent) {
						largestContainer, largestKey, largestContent = part, "text", text
					}
				}
			}
		}
		if largestContainer == nil || len(largestContent) <= 16 {
			break
		}
		maxChars := len(largestContent) / 2
		if maxChars < 16 {
			maxChars = 16
		}
		largestContainer[largestKey] = truncateTextMiddle(largestContent, maxChars)
	}
	// Native Responses items are indivisible: clipping only their display text
	// would leave the actual replay payload oversized. Drop the whole group,
	// including paired tool outputs, if it cannot fit.
	if estimateMessagesTokens(cloned) > budgetTokens {
		return nil
	}
	return cloned
}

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

func estimateMessagesTokens(messages []map[string]any) int {
	totalTokens := 0
	for _, message := range messages {
		if items := responseItemsFromMessage(message); len(items) > 0 {
			for _, item := range items {
				totalTokens += estimateTextTokens(string(item)) + 4
			}
			continue
		}
		for _, key := range []string{"role", "tool_call_id"} {
			if text, ok := message[key].(string); ok {
				totalTokens += estimateTextTokens(text)
			}
		}
		totalTokens += estimateContentTokens(message["content"])
		if toolCalls, ok := message["tool_calls"]; ok && toolCalls != nil {
			encoded, err := json.Marshal(toolCalls)
			if err == nil {
				totalTokens += estimateTextTokens(string(encoded))
			}
		}
	}
	return totalTokens
}

func estimateTextTokens(text string) int {
	if text == "" {
		return 0
	}
	return (len(text) + 3) / 4
}

func estimateContentTokens(content any) int {
	switch typed := content.(type) {
	case string:
		if strings.HasPrefix(typed, "data:image/") {
			return estimateDataURIImageTokens(typed)
		}
		return estimateTextTokens(typed)
	case []any:
		total := 0
		for _, part := range typed {
			total += estimateContentTokens(part)
		}
		return total
	case map[string]any:
		total := 0
		for key, value := range typed {
			switch key {
			case "text", "url", "image_url", "source":
				total += estimateContentTokens(value)
			}
		}
		return total
	default:
		return 0
	}
}

func estimateDataURIImageTokens(dataURI string) int {
	comma := strings.IndexByte(dataURI, ',')
	if comma < 0 {
		return 256
	}
	encodedLength := len(dataURI) - comma - 1
	rawBytes := encodedLength * 3 / 4
	return 256 + (rawBytes+1023)/1024
}

func (a *Agent) logContextBudget(ctx context.Context, rawCount, sanitizedCount, requestCount int, measurement requestTokenMeasurement, pruned bool, summarized bool) {
	a.reportContextUsage(ctx, measurement)
	if a.logWriter == nil {
		return
	}
	fmt.Fprintf(a.logWriter, "[Context] raw_messages=%d sanitized_messages=%d request_messages=%d input_tokens=%d token_source=%s exact=%t pruned=%t summarized=%t target_tokens=%d trigger_tokens=%d\n", rawCount, sanitizedCount, requestCount, measurement.tokens, measurement.source, measurement.exact, pruned, summarized, a.contextConfig.TargetInputTokens, a.contextConfig.CompressionTriggerTokens)
}
