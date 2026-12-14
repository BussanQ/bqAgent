package agent

import (
	"context"
	"fmt"

	"bqagent/internal/tools"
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

func (a *Agent) logContextBudget(ctx context.Context, rawCount, sanitizedCount, requestCount int, measurement requestTokenMeasurement, pruned bool, summarized bool) {
	a.reportContextUsage(ctx, measurement)
	if a.logWriter == nil {
		return
	}
	fmt.Fprintf(a.logWriter, "[Context] raw_messages=%d sanitized_messages=%d request_messages=%d input_tokens=%d token_source=%s exact=%t pruned=%t summarized=%t target_tokens=%d trigger_tokens=%d\n", rawCount, sanitizedCount, requestCount, measurement.tokens, measurement.source, measurement.exact, pruned, summarized, a.contextConfig.TargetInputTokens, a.contextConfig.CompressionTriggerTokens)
}
