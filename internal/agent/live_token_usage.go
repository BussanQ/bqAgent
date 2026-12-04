package agent

import (
	"context"
	"math"
	"sync"

	"bqagent/internal/tools"
)

// LiveTokenUsage covers all model requests in the current user turn, including
// tool-call rounds. Input includes cached input; output includes reasoning when
// the provider includes it in usage. Estimates are never presented as exact.
type LiveTokenUsage struct {
	InputTokens         int
	OutputTokens        int
	InputEstimated      bool
	OutputEstimated     bool
	Calls               int
	CachedInputTokens   int
	CacheWriteTokens    int
	CacheUsageAvailable bool
	ReasoningTokens     int
}

type liveUsageKey struct{}
type liveCallKey struct{}

type liveUsageCollector struct {
	mu    sync.Mutex
	sink  func(LiveTokenUsage)
	calls []*liveUsageCall
	last  LiveTokenUsage
}

type liveUsageCall struct {
	collector         *liveUsageCollector
	usage             LiveTokenUsage
	outputBase        int
	estimatedOutput   float64
	inputReported     bool
	outputReported    bool
	cacheReported     bool
	reasoningReported bool
}

// WithLiveTokenUsage reports changes as soon as provider usage or streamed
// content arrives. It does not make extra token-count requests or delay generation.
func WithLiveTokenUsage(ctx context.Context, sink func(LiveTokenUsage)) context.Context {
	if sink == nil {
		return ctx
	}
	return context.WithValue(ctx, liveUsageKey{}, &liveUsageCollector{sink: sink})
}

func beginLiveTokenCall(ctx context.Context, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (context.Context, func(AssistantMessage)) {
	collector, _ := ctx.Value(liveUsageKey{}).(*liveUsageCollector)
	if collector == nil || ctx.Value(liveCallKey{}) != nil {
		return ctx, func(AssistantMessage) {}
	}
	call := &liveUsageCall{collector: collector, usage: LiveTokenUsage{
		InputTokens: estimateVisibleRequestTokens(messages, definitions, options), InputEstimated: true, OutputEstimated: true,
	}}
	call.change(func() { collector.calls = append(collector.calls, call) })
	ctx = context.WithValue(ctx, liveCallKey{}, call)
	return ctx, func(message AssistantMessage) {
		call.change(func() {
			// Native stream events already supplied the freshest snapshots.
			// Do not replace them with stale/partial usage at stream completion.
			usage := message.Usage
			if call.inputReported {
				usage.PromptTokens, usage.PromptTokensAvailable = 0, false
			}
			if call.cacheReported {
				usage.CachedPromptTokens, usage.CacheWritePromptTokens, usage.CacheUsageAvailable = 0, 0, false
			}
			if call.outputReported {
				usage.CompletionTokens, usage.CompletionTokensAvailable = 0, false
			}
			if call.reasoningReported {
				usage.ReasoningTokens = 0
			}
			call.applyUsage(usage)
			if call.usage.OutputEstimated && !call.outputReported {
				tokens := estimateOutputTokens(message.FinalContent())
				for _, tool := range message.ToolCalls {
					tokens += estimateOutputTokens(tool.Function.Arguments)
				}
				call.usage.OutputTokens = max(call.usage.OutputTokens, int(math.Ceil(tokens)))
			}
		})
	}
}

func reportLiveTokenDelta(ctx context.Context, text string) {
	call, _ := ctx.Value(liveCallKey{}).(*liveUsageCall)
	if call == nil || text == "" {
		return
	}
	call.change(func() {
		call.estimatedOutput += estimateOutputTokens(text)
		call.usage.OutputTokens = call.outputBase + int(math.Ceil(call.estimatedOutput))
		call.usage.OutputEstimated = true
	})
}

// resetLiveTokenOutput discards output counted for a failed stream attempt
// before its retry. Input stays: the retry resends the same request.
func resetLiveTokenOutput(ctx context.Context) {
	call, _ := ctx.Value(liveCallKey{}).(*liveUsageCall)
	if call == nil {
		return
	}
	call.change(func() {
		call.outputBase, call.estimatedOutput, call.outputReported, call.reasoningReported = 0, 0, false, false
		call.usage.OutputTokens, call.usage.OutputEstimated, call.usage.ReasoningTokens = 0, true, 0
	})
}

func (usage TokenUsage) hasMeasuredOutput() bool {
	return !usage.Estimated && (usage.CompletionTokensAvailable || usage.CompletionTokens > 0)
}

func reportLiveTokenUsage(ctx context.Context, usage TokenUsage) {
	if usage.hasMeasuredOutput() {
		if sampler, _ := ctx.Value(outputSamplerKey{}).(*streamSampler); sampler != nil {
			sampler.recordUsage(usage)
		}
	}
	call, _ := ctx.Value(liveCallKey{}).(*liveUsageCall)
	if call == nil {
		return
	}
	call.change(func() { call.applyUsage(usage) })
}

func (call *liveUsageCall) applyUsage(usage TokenUsage) {
	if usage.CacheUsageAvailable || usage.CachedPromptTokens > 0 || usage.CacheWritePromptTokens > 0 {
		call.cacheReported = true
		call.usage.CacheUsageAvailable = true
		call.usage.CachedInputTokens = max(0, usage.CachedPromptTokens)
		call.usage.CacheWriteTokens = max(0, usage.CacheWritePromptTokens)
	}
	if usage.ReasoningTokens > 0 {
		call.reasoningReported = true
		call.usage.ReasoningTokens = usage.ReasoningTokens
	}
	if usage.PromptTokensAvailable || usage.PromptTokens > 0 {
		call.inputReported = true
		call.usage.InputTokens = max(0, usage.PromptTokens)
		call.usage.InputEstimated = usage.Estimated
	}
	if usage.CompletionTokensAvailable || usage.CompletionTokens > 0 {
		call.outputReported = true
		call.usage.OutputTokens = max(0, usage.CompletionTokens)
		call.usage.OutputEstimated = usage.Estimated
		call.outputBase = call.usage.OutputTokens
		call.estimatedOutput = 0
	}
}

func (call *liveUsageCall) change(update func()) {
	collector := call.collector
	collector.mu.Lock()
	defer collector.mu.Unlock()
	update()
	snapshot := LiveTokenUsage{Calls: len(collector.calls)}
	for _, item := range collector.calls {
		snapshot.InputTokens += item.usage.InputTokens
		snapshot.OutputTokens += item.usage.OutputTokens
		snapshot.CachedInputTokens += item.usage.CachedInputTokens
		snapshot.CacheWriteTokens += item.usage.CacheWriteTokens
		snapshot.CacheUsageAvailable = snapshot.CacheUsageAvailable || item.usage.CacheUsageAvailable
		snapshot.ReasoningTokens += item.usage.ReasoningTokens
		snapshot.InputEstimated = snapshot.InputEstimated || item.usage.InputEstimated
		snapshot.OutputEstimated = snapshot.OutputEstimated || item.usage.OutputEstimated
	}
	if snapshot != collector.last {
		collector.last = snapshot
		collector.sink(snapshot)
	}
}

// Estimate (ASCII + 2.75 * non-ASCII) / 4 by Unicode code point.
// Both token increments are exact binary fractions, so splitting text into
// deltas preserves the sum. Only the displayed whole-token count is rounded.
func estimateOutputTokens(text string) float64 {
	var tokens float64
	for _, r := range text {
		if r < 128 {
			tokens += 0.25
		} else {
			tokens += 2.75 / 4
		}
	}
	return tokens
}

func tokenCountValue(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}
