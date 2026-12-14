package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"sync"
	"time"

	"bqagent/internal/tools"
	apptrace "bqagent/internal/trace"
)

type modelPurposeKey struct{}

type instrumentedClient struct {
	trace          *apptrace.Recorder
	stableHash     string
	inner          ChatCompletionClient
	logWriter      io.Writer
	progressWriter io.Writer
}

type synchronizedWriter struct {
	mu    sync.Mutex
	inner io.Writer
}

func (w *synchronizedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.inner.Write(p)
}

func synchronizeLogWriter(writer io.Writer) io.Writer {
	if writer == nil {
		return nil
	}
	if _, ok := writer.(*synchronizedWriter); ok {
		return writer
	}
	return &synchronizedWriter{inner: writer}
}

func instrumentChatCompletionClient(client ChatCompletionClient, logWriter io.Writer, progressWriter io.Writer) ChatCompletionClient {
	if client == nil {
		return client
	}
	logWriter = synchronizeLogWriter(logWriter)
	progressWriter = synchronizeLogWriter(progressWriter)
	if logWriter == nil && progressWriter == nil {
		return client
	}
	return &instrumentedClient{inner: client, logWriter: logWriter, progressWriter: progressWriter}
}

func (c *instrumentedClient) CreateChatCompletion(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition) (message AssistantMessage, err error) {
	startedAt := time.Now()
	reporter := startModelProgressReporter(ctx, c.progressWriter, false)
	defer func() {
		reporter.stop()
		c.recordModel(ctx, model, startedAt, messages, definitions, ChatCompletionOptions{}, message, err)
		c.logModelRequest(ctx, "chat", model, false, startedAt, message, err)
	}()

	message, err = c.inner.CreateChatCompletion(ctx, model, messages, definitions)
	return message, err
}

func (c *instrumentedClient) CountInputTokens(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (InputTokenCount, error) {
	counter, ok := c.inner.(InputTokenCounter)
	if !ok {
		return InputTokenCount{}, ErrInputTokenCountUnsupported
	}
	return counter.CountInputTokens(ctx, model, messages, definitions, options)
}

func (c *instrumentedClient) CreateChatCompletionWithOptions(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (message AssistantMessage, err error) {
	startedAt := time.Now()
	reporter := startModelProgressReporter(ctx, c.progressWriter, false)
	defer func() {
		reporter.stop()
		c.recordModel(ctx, model, startedAt, messages, definitions, options, message, err)
		c.logModelRequest(ctx, "chat", model, false, startedAt, message, err)
	}()

	if client, ok := c.inner.(chatCompletionOptionsClient); ok {
		message, err = client.CreateChatCompletionWithOptions(ctx, model, messages, definitions, options)
		return message, err
	}

	message, err = c.inner.CreateChatCompletion(ctx, model, messages, definitions)
	return message, err
}

func (c *instrumentedClient) CreateChatCompletionStream(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, onChunk func(string)) (AssistantMessage, error) {
	return c.CreateChatCompletionStreamWithOptions(ctx, model, messages, definitions, ChatCompletionOptions{}, onChunk)
}

func (c *instrumentedClient) CreateChatCompletionStreamWithOptions(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, onChunk func(string)) (message AssistantMessage, err error) {
	startedAt := time.Now()
	progressWriter := c.progressWriter
	if progressWriter == nil {
		progressWriter = c.logWriter
	}
	reporter := startModelProgressReporter(ctx, progressWriter, true)
	defer func() {
		reporter.stop()
		c.recordModel(ctx, model, startedAt, messages, definitions, options, message, err)
		c.logModelRequest(ctx, "chat", model, true, startedAt, message, err)
	}()
	if reporter != nil {
		reporter.mu.Lock()
		reporter.diagnosticWriter = c.logWriter
		reporter.mu.Unlock()
		ctx = withModelProgressObserver(ctx, reporter.markActivity)
		ctx = context.WithValue(ctx, streamActivityObserverKey{}, reporter.markTransportActivity)
		ctx = context.WithValue(ctx, providerRetryObserverKey{}, reporter.markRetry)
	}

	wrappedOnChunk := func(chunk string) {
		// Custom clients without an observer fall back to non-empty chunks only.
		if chunk != "" {
			reporter.markActivity()
		}
		if onChunk != nil {
			onChunk(chunk)
		}
	}

	if client, ok := c.inner.(chatCompletionStreamOptionsClient); ok {
		message, err = client.CreateChatCompletionStreamWithOptions(ctx, model, messages, definitions, options, wrappedOnChunk)
		return message, err
	}
	message, err = c.inner.CreateChatCompletionStream(ctx, model, messages, definitions, wrappedOnChunk)
	return message, err
}

func (c *instrumentedClient) logModelRequest(ctx context.Context, requestType, model string, stream bool, startedAt time.Time, message AssistantMessage, err error) {
	if c.logWriter == nil {
		return
	}

	metadata := message.Request
	if err != nil {
		metadata = ProviderRequestMetadataFromError(err)
	}
	for _, recovery := range metadata.Recoveries {
		fmt.Fprintf(c.logWriter, "[ModelRecovery] kind=%s attempt=%d category=%s status_code=%d delay=%s\n",
			recovery.Kind, recovery.Attempt, recovery.Category, recovery.StatusCode, formatDuration(recovery.Delay))
	}

	status := "success"
	extra := fmt.Sprintf(" retry_count=%d", metadata.RetryCount)
	if metadata.ReasoningDowngraded {
		extra += fmt.Sprintf(" reasoning_downgraded=true reasoning_downgrade_source=%s", metadata.ReasoningDowngradeSource)
	}
	if metadata.CacheMode != "" {
		extra += fmt.Sprintf(" cache_mode=%s", metadata.CacheMode)
	}
	if metadata.CacheDowngraded {
		extra += fmt.Sprintf(" cache_downgraded=true cache_downgrade_reason=%s", metadata.CacheDowngradeReason)
	}
	if err != nil {
		status = "error"
		var providerErr *ProviderError
		if errors.As(err, &providerErr) {
			extra += fmt.Sprintf(" error_category=%s", providerErr.Category)
		}
		if ctx.Value(modelPurposeKey{}) != "review" {
			extra += fmt.Sprintf(" error=%q", sanitizeLogValue(err.Error()))
		}
	}

	fmt.Fprintf(c.logWriter, "[Model] request=%s model=%s stream=%t duration=%s status=%s%s\n", requestType, model, stream, formatDuration(time.Since(startedAt)), status, extra)
}

type modelProgressTicker interface {
	C() <-chan time.Time
	Stop()
}

type realModelProgressTicker struct {
	ticker *time.Ticker
}

func (t *realModelProgressTicker) C() <-chan time.Time {
	return t.ticker.C
}

func (t *realModelProgressTicker) Stop() {
	t.ticker.Stop()
}

type modelProgressReporter struct {
	cancel           context.CancelFunc
	done             chan struct{}
	logWriter        io.Writer
	stream           bool
	interval         time.Duration
	lastActivity     time.Time
	lastTransport    time.Time
	lastHeartbeat    time.Time
	lastEvent        string
	label            string
	diagnosticWriter io.Writer
	stalled          bool
	stopped          bool
	mu               sync.Mutex
}

var modelProgressInterval = 10 * time.Second

// modelProgressStallThreshold is the stream idle time after which an explicit
// waiting duration is reported instead of a generic status message.
var modelProgressStallThreshold = 30 * time.Second

const modelProgressStallMarker = "暂无有效进展"
const modelProgressRecoveredMessage = "模型已恢复有效进展"

var modelProgressMessages = []string{
	"Assembling…",
	"Boiling…",
	"Calculating…",
	"Coalescing…",
	"Smooshing…",
	"Distilling…",
	"Formatting…",
	"Exploring…",
}

var newModelProgressTicker = func(interval time.Duration) modelProgressTicker {
	return &realModelProgressTicker{ticker: time.NewTicker(interval)}
}

var modelProgressNow = time.Now
var selectModelProgressMessage = randomModelProgressMessage

type modelProgressLabelKey struct{}

func startModelProgressReporter(ctx context.Context, logWriter io.Writer, stream bool) *modelProgressReporter {
	if logWriter == nil || modelProgressInterval <= 0 {
		return nil
	}

	progressCtx, cancel := context.WithCancel(ctx)
	label, _ := ctx.Value(modelProgressLabelKey{}).(string)
	reporter := &modelProgressReporter{
		label:        label,
		cancel:       cancel,
		done:         make(chan struct{}),
		logWriter:    logWriter,
		stream:       stream,
		interval:     modelProgressInterval,
		lastActivity: modelProgressNow(),
	}
	ticker := newModelProgressTicker(reporter.interval)
	go reporter.run(progressCtx, ticker)
	return reporter
}

func (r *modelProgressReporter) run(ctx context.Context, ticker modelProgressTicker) {
	defer close(r.done)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			r.emit()
		}
	}
}

// emit writes while holding mu so stall and recovery lines stay ordered.
func (r *modelProgressReporter) emit() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	if r.label != "" {
		fmt.Fprintln(r.logWriter, r.label)
		return
	}
	if !r.stream {
		fmt.Fprintf(r.logWriter, "%s\n", selectModelProgressMessage(modelProgressMessages))
		return
	}
	idle := modelProgressNow().Sub(r.lastActivity)
	if idle < r.interval {
		return
	}
	if modelProgressStallThreshold > 0 && idle >= modelProgressStallThreshold {
		r.stalled = true
		fmt.Fprintf(r.logWriter, "距上次有效进展已 %s，%s，仍在等待\n", formatWaitDuration(idle), modelProgressStallMarker)
		if r.diagnosticWriter != nil {
			fmt.Fprintf(r.diagnosticWriter, "[ModelWait] progress_idle=%s transport_idle=%s heartbeat_idle=%s last_event=%q\n",
				formatWaitDuration(idle), activityAge(r.lastTransport), activityAge(r.lastHeartbeat), sanitizeLogValue(r.lastEvent))
		}
		return
	}
	fmt.Fprintf(r.logWriter, "%s\n", selectModelProgressMessage(modelProgressMessages))
}

func activityAge(last time.Time) string {
	if last.IsZero() {
		return "none"
	}
	return formatWaitDuration(modelProgressNow().Sub(last))
}

func (r *modelProgressReporter) markTransportActivity(kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	r.lastTransport = modelProgressNow()
	if kind == "heartbeat" {
		r.lastHeartbeat = r.lastTransport
	}
	if strings.HasPrefix(kind, "event:") {
		r.lastEvent = strings.TrimPrefix(kind, "event:")
	}
}

func (r *modelProgressReporter) markRetry(retry int, delay time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	fmt.Fprintf(r.logWriter, "上游请求中断，将在 %s 后自动重试（第 %d/%d 次）\n", formatWaitDuration(delay), retry, providerMaxRetries)
	// Waiting for a new attempt is not evidence that model output recovered.
	r.lastActivity = modelProgressNow().Add(delay)
	r.lastTransport = time.Time{}
	r.lastHeartbeat = time.Time{}
	r.lastEvent = ""
	r.stalled = false
}

func formatWaitDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

func (r *modelProgressReporter) markActivity() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	r.lastActivity = modelProgressNow()
	if r.stalled {
		r.stalled = false
		fmt.Fprintf(r.logWriter, "%s\n", modelProgressRecoveredMessage)
	}
}

func (r *modelProgressReporter) stop() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
	r.cancel()
	<-r.done
}

func randomModelProgressMessage(messages []string) string {
	if len(messages) == 0 {
		return "仍在推理中：后台任务仍在运行。"
	}
	index, err := rand.Int(rand.Reader, big.NewInt(int64(len(messages))))
	if err != nil {
		return messages[0]
	}
	return messages[int(index.Int64())]
}

func logToolTiming(logWriter io.Writer, toolName string, duration time.Duration, err error, execution apptrace.ToolExecution) {
	if logWriter == nil {
		return
	}

	status := "success"
	extra := ""
	if err != nil {
		status = "error"
		extra = fmt.Sprintf(" error=%q", sanitizeLogValue(err.Error()))
	}

	if execution.JobID != "" {
		status = execution.ExecutionStatus
		extra += fmt.Sprintf(" execution_status=%s job_id=%s", execution.ExecutionStatus, execution.JobID)
		if execution.ExitCode != nil {
			extra += fmt.Sprintf(" exit_code=%d", *execution.ExitCode)
		}
		if execution.ResultDelivered != nil {
			extra += fmt.Sprintf(" result_delivered=%t", *execution.ResultDelivered)
		}
	}
	fmt.Fprintf(logWriter, "[Tool] name=%s duration=%s status=%s call_status=%s%s\n", toolName, formatDuration(duration), status, execution.CallStatus, extra)
}

func logTurnTiming(logWriter io.Writer, actualIterations int, duration time.Duration, err error) {
	if logWriter == nil {
		return
	}

	status := "success"
	extra := ""
	if err != nil {
		status = "error"
		extra = fmt.Sprintf(" error=%q", sanitizeLogValue(err.Error()))
	}

	fmt.Fprintf(logWriter, "[Turn] iterations=%d duration=%s status=%s%s\n", actualIterations, formatDuration(duration), status, extra)
}

func formatDuration(duration time.Duration) string {
	if duration < time.Microsecond {
		return duration.String()
	}
	if duration < time.Millisecond {
		return duration.Round(time.Microsecond).String()
	}
	return duration.Round(time.Millisecond).String()
}

func sanitizeLogValue(value string) string {
	value = strings.ReplaceAll(value, "\n", " ")
	value = strings.ReplaceAll(value, "\r", " ")
	return strings.TrimSpace(value)
}

func (c *instrumentedClient) recordModel(ctx context.Context, model string, modelStartedAt time.Time, requestMessages []map[string]any, definitions []tools.Definition, completionOptions ChatCompletionOptions, message AssistantMessage, requestErr error) {
	purpose, _ := ctx.Value(modelPurposeKey{}).(string)
	if purpose == "" {
		purpose = "main"
	}
	if c.trace != nil {
		usage := message.Usage
		if usage.TotalTokens == 0 {
			if !usage.PromptTokensAvailable && usage.PromptTokens == 0 {
				usage.PromptTokens = estimateMessagesTokens(requestMessages)
				usage.Estimated = true
			}
			if !usage.CompletionTokensAvailable && usage.CompletionTokens == 0 {
				usage.CompletionTokens = maxInt(1, len(message.DisplayContent())/4)
				usage.Estimated = true
			}
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		}
		requestMetadata := message.Request
		if requestErr != nil {
			requestMetadata = ProviderRequestMetadataFromError(requestErr)
		}
		cacheMode := requestMetadata.CacheMode
		if cacheMode == "" {
			cacheMode = completionOptions.PromptCache.Mode
		}
		traceRecoveries := make([]apptrace.ModelRecovery, 0, len(requestMetadata.Recoveries))
		for _, recovery := range requestMetadata.Recoveries {
			traceRecoveries = append(traceRecoveries, apptrace.ModelRecovery{
				Kind: recovery.Kind, Attempt: recovery.Attempt, Category: string(recovery.Category),
				StatusCode: recovery.StatusCode, DelayMS: recovery.Delay.Milliseconds(),
			})
		}
		c.trace.ModelCallWithMetadata(apptrace.HashJSON(requestMessages), apptrace.TokenUsage{
			PromptTokens: usage.PromptTokens, CompletionTokens: usage.CompletionTokens,
			CachedPromptTokens: usage.CachedPromptTokens, CacheWritePromptTokens: usage.CacheWritePromptTokens,
			TotalTokens: usage.TotalTokens, Estimated: usage.Estimated,
		}, time.Since(modelStartedAt), requestErr, apptrace.ModelCallMetadata{
			Purpose: purpose, Model: model, RetryCount: requestMetadata.RetryCount, ReasoningDowngraded: requestMetadata.ReasoningDowngraded,
			ReasoningDowngradeSource: requestMetadata.ReasoningDowngradeSource, Recoveries: traceRecoveries,
			StablePromptHash: c.stableHash, ToolSetHash: apptrace.HashJSON(definitions),
			CacheMode: cacheMode, CacheDowngradeReason: requestMetadata.CacheDowngradeReason,
		})
	}
}
