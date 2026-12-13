package agent

import (
	"context"
	"log"
	"math"
	"sync"
	"time"

	"bqagent/internal/tools"
)

type TurnGenerationMetrics struct {
	Available           bool
	FirstTokenLatency   time.Duration
	PromptTokens        int
	CachedPromptTokens  int
	CacheUsageAvailable bool
	CompletionTokens    int
	ReasoningTokens     int
	GenerationDuration  time.Duration
	TokensPerSecond     float64
	CacheMetrics        TurnCacheMetrics
}

type TurnCacheMetrics struct {
	Available           bool
	Calls               int
	InputTokens         int
	CacheReadTokens     int
	CacheWriteTokens    int
	UncachedInputTokens int
	HitRate             float64
}

type generationMetricsContextKey struct{}

// Internal streams contribute usage but must not replace the user's answer
// as the source of latency and speed metrics.
type internalGenerationKey struct{}

type generationLogKey struct{}

// WithGenerationSpeedLog records the numerator and clock window of each completed
// stream in the caller's diagnostic log. No model output is logged.
func WithGenerationSpeedLog(ctx context.Context, logger *log.Logger) context.Context {
	return context.WithValue(ctx, generationLogKey{}, logger)
}

type generationCandidate struct {
	content                 string
	firstTokenLatency       time.Duration
	promptTokens            int
	cachedPromptTokens      int
	cacheUsageAvailable     bool
	completionTokens        int
	reasoningTokens         int
	generationDuration      time.Duration
	firstOutput, lastOutput time.Time
	tokensPerSecond         float64
	streamUpdates           int
	// reasoningStreamed is set when reasoning deltas arrived inside the
	// window, so reasoning tokens were generated within it.
	reasoningStreamed bool
	// hiddenReasoning is set when the stream carried a reasoning item whose
	// content was not streamed (encrypted or redacted).
	hiddenReasoning bool
	// observedTokens estimates the output actually streamed inside the
	// window (deltas after the first), from text length.
	observedTokens float64
	// estimatedTail covers later deltas beyond the last cumulative usage snapshot.
	estimatedTail      float64
	firstChunkTokens   float64
	firstUsage         TokenUsage
	completionReported bool
}

// minSpeedWindow is the shortest first-to-last-delta window a rate is taken
// from. Like ccstatusline, speed is only meaningful over a long enough span:
// a few-millisecond gap between the first deltas turns one chunk into
// thousands of tok/s. The window still excludes TTFT.
const minSpeedWindow = time.Second

// The first text update measures TTFT. Same-tick delivery (a buffered dump
// with sub-millisecond spacing) is rejected, since its window does not
// reflect generation. Pauses stay in the denominator.
func (candidate generationCandidate) reliableStream() bool {
	const minAverageGap = time.Millisecond
	if candidate.streamUpdates < 1 || candidate.generationDuration < minSpeedWindow {
		return false
	}
	return candidate.generationDuration/time.Duration(candidate.streamUpdates) >= minAverageGap
}

// ratedTokens returns the numerator and its source for the window after the first
// output delta. Streamed reasoning counts, as in ccstatusline. Hidden
// reasoning (e.g. Responses models that do not stream it) is generated before
// the window opens, so its tokens are excluded instead of being divided by a
// window that does not contain them. When the stream shows hidden reasoning
// and usage cannot isolate it, only the streamed estimate is rated: either
// reasoning_tokens is missing (some proxies), or reasoning was also streamed
// (e.g. Anthropic thinking mixed with redacted_thinking), so reasoning_tokens
// would mix in-window and hidden tokens. Usage is otherwise authoritative:
// the text estimate is too rough to override it.
func (candidate generationCandidate) ratedTokens() (float64, string) {
	if !candidate.reliableStream() {
		return 0, "unmeasurable"
	}
	if candidate.hiddenReasoning && (candidate.reasoningStreamed || candidate.reasoningTokens == 0) {
		return candidate.observedTokens + candidate.estimatedTail, "text_estimate_hidden_reasoning"
	}
	tokens := float64(candidate.completionTokens)
	if !candidate.reasoningStreamed {
		tokens -= float64(candidate.reasoningTokens)
	}
	// Usage covers the entire response, while the clock starts when the
	// first chunk has already arrived. Use its reported count if available,
	// otherwise estimate its share of the billed tokens by relative size.
	firstTokens := 1.0
	if candidate.firstUsage.CompletionTokensAvailable {
		firstTokens = float64(candidate.firstUsage.CompletionTokens)
		if !candidate.reasoningStreamed {
			firstTokens = max(0, firstTokens-float64(candidate.firstUsage.ReasoningTokens))
		}
	} else if totalEstimate := candidate.firstChunkTokens + candidate.observedTokens; tokens >= 2 && totalEstimate > 0 {
		firstTokens = min(tokens-1, max(1, math.Round(tokens*candidate.firstChunkTokens/totalEstimate)))
	}
	tokens -= firstTokens
	if tokens <= 0 && !candidate.completionReported {
		return candidate.observedTokens, "text_estimate"
	}
	if candidate.estimatedTail > 0 {
		return max(0, tokens) + candidate.estimatedTail, "usage_and_text_estimate"
	}
	return max(0, tokens), "usage"
}

// measure fixes the final rate used by the log, live flush, and turn metrics.
func (candidate *generationCandidate) measure() (float64, string) {
	tokens, source := candidate.ratedTokens()
	candidate.tokensPerSecond = candidate.speedFor(tokens)
	return tokens, source
}

func (candidate generationCandidate) speedFor(tokens float64) float64 {
	if tokens <= 0 {
		return 0
	}
	return tokens / candidate.generationDuration.Seconds()
}

type turnGenerationCollector struct {
	mu        sync.Mutex
	candidate generationCandidate
	hasValue  bool
	cache     TurnCacheMetrics
	// lastSpeed is the latest reliable per-call speed, including tool-call
	// rounds, used when the final text call itself has no reliable sample.
	lastSpeed float64
}

// recordSpeed keeps a measurable call rate and returns the rate the turn
// metrics will report if this call ends the turn, so live consumers can
// converge on the final value (0 when no call has been measurable).
func (collector *turnGenerationCollector) recordSpeed(speed float64) float64 {
	if collector == nil {
		return speed
	}
	collector.mu.Lock()
	defer collector.mu.Unlock()
	if speed > 0 {
		collector.lastSpeed = speed
	}
	return collector.lastSpeed
}

func (collector *turnGenerationCollector) recordUsage(usage TokenUsage) {
	if collector == nil {
		return
	}
	collector.mu.Lock()
	collector.cache.Calls++
	collector.cache.InputTokens += usage.PromptTokens
	collector.cache.CacheReadTokens += usage.CachedPromptTokens
	collector.cache.CacheWriteTokens += usage.CacheWritePromptTokens
	collector.cache.Available = collector.cache.Available || usage.CacheUsageAvailable
	collector.mu.Unlock()
}

func (collector *turnGenerationCollector) record(candidate generationCandidate) {
	if collector == nil {
		return
	}
	collector.mu.Lock()
	collector.candidate = candidate
	collector.hasValue = true
	collector.mu.Unlock()
}

func (collector *turnGenerationCollector) metricsFor(result string) TurnGenerationMetrics {
	if collector == nil {
		return TurnGenerationMetrics{}
	}
	collector.mu.Lock()
	candidate, ok := collector.candidate, collector.hasValue
	cache := collector.cache
	lastSpeed := collector.lastSpeed
	collector.mu.Unlock()
	cache.UncachedInputTokens = cache.InputTokens - cache.CacheReadTokens - cache.CacheWriteTokens
	if cache.UncachedInputTokens < 0 {
		cache.UncachedInputTokens = 0
	}
	if cache.InputTokens > 0 {
		cache.HitRate = float64(cache.CacheReadTokens) / float64(cache.InputTokens)
	}
	if !ok || candidate.content != result {
		return TurnGenerationMetrics{CacheMetrics: cache, TokensPerSecond: lastSpeed}
	}

	metrics := TurnGenerationMetrics{
		Available:           true,
		FirstTokenLatency:   candidate.firstTokenLatency,
		PromptTokens:        candidate.promptTokens,
		CachedPromptTokens:  candidate.cachedPromptTokens,
		CacheUsageAvailable: candidate.cacheUsageAvailable,
		CompletionTokens:    candidate.completionTokens,
		ReasoningTokens:     candidate.reasoningTokens,
		GenerationDuration:  candidate.generationDuration,
		CacheMetrics:        cache,
	}
	if metrics.TokensPerSecond = candidate.tokensPerSecond; metrics.TokensPerSecond <= 0 {
		metrics.TokensPerSecond = lastSpeed
	}
	return metrics
}

func withTurnGenerationCollector(ctx context.Context) (context.Context, *turnGenerationCollector) {
	collector := &turnGenerationCollector{}
	return context.WithValue(ctx, generationMetricsContextKey{}, collector), collector
}

func turnGenerationCollectorFromContext(ctx context.Context) *turnGenerationCollector {
	collector, _ := ctx.Value(generationMetricsContextKey{}).(*turnGenerationCollector)
	return collector
}

type generationMetricsClient struct {
	inner ChatCompletionClient
	now   func() time.Time
}

func instrumentGenerationMetrics(client ChatCompletionClient) ChatCompletionClient {
	if client == nil {
		return nil
	}
	return &generationMetricsClient{inner: client, now: time.Now}
}

func (client *generationMetricsClient) CreateChatCompletion(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition) (AssistantMessage, error) {
	ctx, finishUsage := beginLiveTokenCall(ctx, messages, definitions, ChatCompletionOptions{})
	message, err := client.inner.CreateChatCompletion(ctx, model, messages, definitions)
	finishUsage(message)
	turnGenerationCollectorFromContext(ctx).recordUsage(message.Usage)
	return message, err
}

func (client *generationMetricsClient) CountInputTokens(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (InputTokenCount, error) {
	counter, ok := client.inner.(InputTokenCounter)
	if !ok {
		return InputTokenCount{}, ErrInputTokenCountUnsupported
	}
	return counter.CountInputTokens(ctx, model, messages, definitions, options)
}

func (client *generationMetricsClient) CreateChatCompletionWithOptions(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (AssistantMessage, error) {
	ctx, finishUsage := beginLiveTokenCall(ctx, messages, definitions, options)
	var message AssistantMessage
	var err error
	if inner, ok := client.inner.(chatCompletionOptionsClient); ok {
		message, err = inner.CreateChatCompletionWithOptions(ctx, model, messages, definitions, options)
	} else {
		message, err = client.inner.CreateChatCompletion(ctx, model, messages, definitions)
	}
	turnGenerationCollectorFromContext(ctx).recordUsage(message.Usage)
	finishUsage(message)
	return message, err
}

func (client *generationMetricsClient) CreateChatCompletionStream(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, onChunk func(string)) (AssistantMessage, error) {
	return client.CreateChatCompletionStreamWithOptions(ctx, model, messages, definitions, ChatCompletionOptions{}, onChunk)
}

func (client *generationMetricsClient) CreateChatCompletionStreamWithOptions(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, onChunk func(string)) (AssistantMessage, error) {
	// Only the outer metrics wrapper counts visible deltas. Native adapters
	// separately report reasoning, tool arguments, and authoritative usage.
	countsLiveDeltas := ctx.Value(liveCallKey{}) == nil
	ctx, finishUsage := beginLiveTokenCall(ctx, messages, definitions, options)
	// The outermost wrapper owns sampling; native adapters feed reasoning and
	// tool-argument deltas into it through reportOutputDelta.
	sampler, ownsSampler := ctx.Value(outputSamplerKey{}).(*streamSampler)
	internal, _ := ctx.Value(internalGenerationKey{}).(bool)
	if !ownsSampler || sampler == nil {
		sampler = &streamSampler{startedAt: client.now(), now: client.now}
		if !internal {
			sampler.live = beginLiveSpeed(ctx)
		}
		ctx = context.WithValue(ctx, outputSamplerKey{}, sampler)
		if sampler.live != nil {
			ctx = context.WithValue(ctx, liveSpeedKey{}, sampler.live)
		}
		ownsSampler = true
	} else {
		ownsSampler = false
	}
	live := sampler.live
	if ownsSampler || countsLiveDeltas {
		// A provider retry after streamed output starts a fresh response; drop
		// the failed attempt's samples and output estimate instead of adding
		// the new response to them.
		resetSampler, resetUsage := ownsSampler, countsLiveDeltas
		ctx = withStreamRetryObserver(ctx, func() {
			if resetSampler {
				sampler.restart()
			}
			if resetUsage {
				resetLiveTokenOutput(ctx)
			}
		})
	}
	wrappedOnChunk := func(chunk string) {
		if chunk != "" && ownsSampler {
			sampler.text(chunk)
		}
		if countsLiveDeltas {
			reportLiveTokenDelta(ctx, chunk)
		}
		if onChunk != nil {
			onChunk(chunk)
		}
	}

	var (
		message AssistantMessage
		err     error
	)
	if inner, ok := client.inner.(chatCompletionStreamOptionsClient); ok {
		message, err = inner.CreateChatCompletionStreamWithOptions(ctx, model, messages, definitions, options, wrappedOnChunk)
	} else {
		message, err = client.inner.CreateChatCompletionStream(ctx, model, messages, definitions, wrappedOnChunk)
	}
	turnGenerationCollectorFromContext(ctx).recordUsage(message.Usage)
	finishUsage(message)
	if internal || !ownsSampler || err != nil || sampler.firstOutputAt().IsZero() {
		return message, err
	}
	candidate := sampler.candidate(message)
	tokens, source := candidate.measure()
	turnSpeed := turnGenerationCollectorFromContext(ctx).recordSpeed(candidate.tokensPerSecond)
	if logger, _ := ctx.Value(generationLogKey{}).(*log.Logger); logger != nil {
		logger.Printf("generation_speed model=%q source=%s rated_tokens=%.2f start=%s end=%s duration_s=%.6f tok_s=%.3f turn_tok_s=%.3f completion_tokens=%d reasoning_tokens=%d streamed_reasoning=%t hidden_reasoning=%t",
			model, source, tokens, candidate.firstOutput.Format(time.RFC3339Nano), candidate.lastOutput.Format(time.RFC3339Nano),
			candidate.generationDuration.Seconds(), candidate.tokensPerSecond, turnSpeed, candidate.completionTokens, candidate.reasoningTokens,
			candidate.reasoningStreamed, candidate.hiddenReasoning)
	}
	// Replace (or retract) live samples with the value the API will report,
	// e.g. when later deltas arrive as a buffered dump and fail the check.
	live.flush(turnSpeed)
	if len(message.ToolCalls) > 0 || message.FinalContent() == "" || candidate.firstTokenLatency < 0 {
		return message, nil
	}
	turnGenerationCollectorFromContext(ctx).record(candidate)
	return message, nil
}

type outputSamplerKey struct{}

// streamSampler records the output deltas of one streamed call: visible text
// plus reasoning and tool arguments, which providers bill as output tokens
// (the same scope as ccstatusline's output speed). The first output delta is
// excluded from speed; the first visible text delta still defines TTFT.
type streamSampler struct {
	mu                                   sync.Mutex
	now                                  func() time.Time
	live                                 *liveSpeedCall
	startedAt, firstChunkAt, lastChunkAt time.Time
	firstTextAt                          time.Time
	streamUpdates                        int
	sawReasoning, hiddenReasoning        bool
	// The speed window starts after the first delta.
	estimatedTokens, firstChunkTokens float64
	// A cumulative count covers all deltas through its event. Only estimate
	// the tail after that snapshot when later events omit usage.
	usage, firstUsage TokenUsage
	estimateAtUsage   float64
	pendingUsage      bool
}

type outputKind int

const (
	outputText outputKind = iota
	outputToolArguments
	outputReasoning
	outputReasoningSummary
)

// reportOutputDelta feeds streamed tool arguments into the live token count
// and the call's speed sample.
func reportOutputDelta(ctx context.Context, text string) {
	reportSampledDelta(ctx, text, outputToolArguments)
}

// reportReasoningDelta is reportOutputDelta for streamed reasoning, which
// also marks the call's reasoning tokens as generated inside the window.
func reportReasoningDelta(ctx context.Context, text string) {
	reportSampledDelta(ctx, text, outputReasoning)
}

// reportReasoningSummaryDelta is for streamed reasoning summaries. They are
// streamed output, but the reasoning they summarize was generated hidden
// before them, so its tokens are not attributed to the window.
func reportReasoningSummaryDelta(ctx context.Context, text string) {
	reportSampledDelta(ctx, text, outputReasoningSummary)
}

// reportHiddenReasoning marks that the call generated reasoning that was not
// streamed, e.g. an encrypted Responses reasoning item or a redacted
// Anthropic thinking block.
func reportHiddenReasoning(ctx context.Context) {
	if sampler, _ := ctx.Value(outputSamplerKey{}).(*streamSampler); sampler != nil {
		sampler.mu.Lock()
		sampler.hiddenReasoning = true
		sampler.mu.Unlock()
	}
}

func reportSampledDelta(ctx context.Context, text string, kind outputKind) {
	reportLiveTokenDelta(ctx, text)
	if sampler, _ := ctx.Value(outputSamplerKey{}).(*streamSampler); sampler != nil {
		sampler.record(text, kind)
	}
}

func (sampler *streamSampler) text(chunk string) {
	sampler.record(chunk, outputText)
}

// restart begins a fresh sample window at the retry, keeping the live sink.
func (sampler *streamSampler) restart() {
	sampler.mu.Lock()
	defer sampler.mu.Unlock()
	sampler.startedAt = sampler.now()
	sampler.firstChunkAt, sampler.lastChunkAt, sampler.firstTextAt = time.Time{}, time.Time{}, time.Time{}
	sampler.streamUpdates, sampler.estimatedTokens, sampler.firstChunkTokens = 0, 0, 0
	sampler.sawReasoning, sampler.hiddenReasoning = false, false
	sampler.usage, sampler.firstUsage = TokenUsage{}, TokenUsage{}
	sampler.estimateAtUsage, sampler.pendingUsage = 0, false
	sampler.live.restart()
}

func (sampler *streamSampler) record(chunk string, kind outputKind) {
	if chunk == "" {
		return
	}
	sampler.mu.Lock()
	at := sampler.now()
	switch kind {
	case outputText:
		if sampler.firstTextAt.IsZero() {
			sampler.firstTextAt = at
		}
	case outputReasoning:
		sampler.sawReasoning = true
	case outputReasoningSummary:
		sampler.hiddenReasoning = true
	}
	sampler.add(chunk, at)
	due := !sampler.pendingUsage && sampler.live.due(at)
	var speed float64
	if due {
		speed = sampler.liveSpeedLocked()
	}
	sampler.mu.Unlock()
	if due {
		sampler.live.report(speed, at, false)
	}
}

func (sampler *streamSampler) add(chunk string, at time.Time) {
	if sampler.firstChunkAt.IsZero() {
		sampler.firstChunkAt = at
		sampler.firstChunkTokens = estimateOutputTokens(chunk)
	} else {
		sampler.streamUpdates++
		sampler.estimatedTokens += estimateOutputTokens(chunk)
	}
	sampler.lastChunkAt = at
}

func (sampler *streamSampler) firstOutputAt() time.Time {
	sampler.mu.Lock()
	defer sampler.mu.Unlock()
	return sampler.firstChunkAt
}

func (sampler *streamSampler) candidate(message AssistantMessage) generationCandidate {
	sampler.mu.Lock()
	defer sampler.mu.Unlock()
	return sampler.candidateLocked(message)
}

func (sampler *streamSampler) candidateLocked(message AssistantMessage) generationCandidate {
	firstTokenLatency := time.Duration(-1)
	if !sampler.firstTextAt.IsZero() {
		firstTokenLatency = sampler.firstTextAt.Sub(sampler.startedAt)
	}
	usage := message.Usage
	covered := sampler.estimatedTokens
	// An adapter's final message may omit usage or repeat the last snapshot.
	// Match that count to the deltas it covers and estimate only newer deltas.
	if !usage.hasMeasuredOutput() || (sampler.usage.hasMeasuredOutput() && usage.CompletionTokens <= sampler.usage.CompletionTokens) {
		usage = TokenUsage{}
		if sampler.firstUsage.hasMeasuredOutput() || sampler.estimateAtUsage > 0 {
			usage = sampler.usage
			covered = sampler.estimateAtUsage
		}
	}
	return generationCandidate{
		content:             message.FinalContent(),
		firstTokenLatency:   firstTokenLatency,
		promptTokens:        message.Usage.PromptTokens,
		cachedPromptTokens:  message.Usage.CachedPromptTokens,
		cacheUsageAvailable: message.Usage.CacheUsageAvailable,
		completionTokens:    usage.CompletionTokens,
		reasoningTokens:     usage.ReasoningTokens,
		generationDuration:  sampler.lastChunkAt.Sub(sampler.firstChunkAt),
		firstOutput:         sampler.firstChunkAt,
		lastOutput:          sampler.lastChunkAt,
		streamUpdates:       sampler.streamUpdates,
		reasoningStreamed:   sampler.sawReasoning,
		hiddenReasoning:     sampler.hiddenReasoning,
		observedTokens:      covered,
		estimatedTail:       sampler.estimatedTokens - covered,
		firstChunkTokens:    sampler.firstChunkTokens,
		firstUsage:          sampler.firstUsage,
		completionReported:  usage.hasMeasuredOutput(),
	}
}

// Some providers send deltas and their cumulative usage in one event. Wait
// for all those deltas before publishing, so an estimate cannot take the
// throttle slot reserved for the measured sample.
func beginStreamUsage(ctx context.Context, usage TokenUsage) {
	if !usage.hasMeasuredOutput() {
		return
	}
	if sampler, _ := ctx.Value(outputSamplerKey{}).(*streamSampler); sampler != nil && sampler.live != nil {
		sampler.mu.Lock()
		sampler.pendingUsage = true
		sampler.mu.Unlock()
	}
}

func (sampler *streamSampler) recordUsage(usage TokenUsage) {
	sampler.mu.Lock()
	sampler.pendingUsage = false
	at := sampler.lastChunkAt
	if usage.CompletionTokens < sampler.usage.CompletionTokens {
		sampler.mu.Unlock()
		return
	}
	usage.CompletionTokensAvailable = true
	if !at.IsZero() && sampler.streamUpdates == 0 {
		sampler.firstUsage = usage
	}
	sampler.usage = usage
	sampler.estimateAtUsage = sampler.estimatedTokens
	var speed float64
	if sampler.live != nil {
		speed = sampler.liveSpeedLocked()
	}
	sampler.mu.Unlock()
	sampler.live.report(speed, at, true)
}

func (sampler *streamSampler) liveSpeedLocked() float64 {
	candidate := sampler.candidateLocked(AssistantMessage{})
	tokens, _ := candidate.ratedTokens()
	return candidate.speedFor(tokens)
}
