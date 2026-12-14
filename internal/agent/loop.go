package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bqagent/internal/taskstate"
	"bqagent/internal/tools"
	apptrace "bqagent/internal/trace"
	"bqagent/internal/transcript"
	"bqagent/internal/turn"
)

const (
	// DefaultMaxIterations is the single canonical loop cap shared by every mode.
	// With auto-compaction the loop continues on a budget-bounded context, so this
	// is a runaway safety valve, not a task limit. Override with AGENT_MAX_ITERATIONS.
	DefaultMaxIterations                = 1000
	DefaultContextCompressionPercent    = 85
	DefaultContextCompressionTokens     = DefaultContextMaxInputTokens * DefaultContextCompressionPercent / 100
	DefaultContextTargetInputTokens     = 18000 // 9% of the default total budget.
	DefaultContextResponseReserveTokens = 4000
	DefaultContextMaxInputTokens        = 200000
	DefaultContextKeepLastTurns         = 6
	DefaultExactCountTriggerPercent     = 100 // Count exactly when approaching the compression trigger.
	EarlierConversationSummaryPrefix    = "Summary of earlier conversation:\n"
	// maxParallelTools caps how many independent tool calls in one assistant turn
	// run concurrently.
	maxParallelTools                    = 8
	maxTruncatedToolRecoveries          = 3
	maxEmptyFinalRecoveries             = 2
	truncatedToolBatchError             = "Error: Tool batch was not executed because the model output reached its token limit. No side effects occurred. Resend the complete tool-call batch with complete JSON arguments."
	truncatedToolRecoveryStoppedMessage = "Tool-call recovery stopped after repeated output-token truncation. Increase the model output-token limit or request a smaller tool-call batch; no tools from the truncated batches were executed."
	emptyFinalRecoveryPrompt            = "The previous assistant response contained no usable final content. Continue the task from the existing conversation and completed tool results. If additional work or verification is needed, call the required tools now. Otherwise provide a concise final answer stating what was completed and any verification limitations. Do not return an empty response."
	emptySearchRecoveryPrompt           = "The same search returned no results again. Repeating it cannot advance the task. Continue this same turn with different search arguments or another exploration tool such as read_file or bash."
)

var errEmptyFinalResponse = errors.New("model returned an empty final response")

type MessageRecorder interface {
	RecordMessage(message map[string]any) error
}

type ToolEvent struct {
	Edits  *transcript.FileEdits `json:"edits,omitempty"`
	TurnID string                `json:"turn_id,omitempty"`
	Sender string                `json:"sender,omitempty"`
	apptrace.ToolExecution
	Source     string         `json:"source,omitempty"`
	Kind       string         `json:"-"`
	Seq        uint64         `json:"seq"`
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Status     string         `json:"status"`
	Arguments  map[string]any `json:"arguments,omitempty"`
	Preview    string         `json:"preview,omitempty"`
	DurationMS int64          `json:"duration_ms,omitempty"`
	Truncated  bool           `json:"truncated"`
}

type ToolEventSink interface {
	EmitToolEvent(ToolEvent)
}

type ContextCheckpointRecorder interface {
	SaveCheckpointSummary(summary string, tailMessages []map[string]any, systemPrompt string) error
}

type PromptContextCheckpointRecorder interface {
	SaveCheckpointSummaryWithPrompt(summary string, tailMessages []map[string]any, systemPrompt, stableHash string, promptMessageCount int) error
}

type ContextConfig struct {
	Enabled                   bool
	MaxInputTokens            int
	CompressionTriggerTokens  int // Optional absolute override; zero derives from the total budget.
	CompressionTriggerPercent int
	TargetInputTokens         int
	ResponseReserveTokens     int
	KeepLastTurns             int
	ExactCountTriggerPercent  int
	SummarizationEnabled      bool
	SummaryTriggerTokens      int
	SummaryModel              string
}

type promptUsageBaseline struct {
	model            string
	apiType          APIType
	messageHashes    []string
	requestShapeHash string
	promptTokens     int
}

type requestTokenMeasurement struct {
	tokens int
	source string
	exact  bool
}

// StageConfig bounds one interactive exploration stage without changing the
// higher global runaway limit used by CLI runs. When a budget or loop guard is
// reached, the agent produces and persists a checkpoint summary so the next
// user turn can continue from the same session.
type StageConfig struct {
	MaxIterations        int
	Timeout              time.Duration
	LoopProtection       bool
	ImmediateProgress    bool
	EmitProgress         bool
	DuplicateCallLimit   int
	RepeatedFailureLimit int
}

type Options struct {
	ReadOnly bool
	// EnableNativeWebSearch allows adding model-backed search to an explicitly
	// supplied toolset. Default toolsets enable it automatically.
	EnableNativeWebSearch bool

	TurnID          string
	MessageSink     turn.Sink
	TaskRelation    turn.Relation
	TaskStore       taskstate.Store
	SystemPrompt    string
	Prompt          PromptSnapshot
	APIType         APIType
	LogWriter       io.Writer
	ToolDefinitions []tools.Definition
	Functions       map[string]tools.Function
	Recorder        MessageRecorder
	Stream          bool
	WorkspaceRoot   string
	ProgressWriter  io.Writer
	TokenSink       io.Writer
	ToolEventSink   ToolEventSink
	Context         ContextConfig
	Stage           StageConfig
	// InvestigationRoundLimit sets the first convergence budget; subsequent
	// intervals halve toward a decision reminder. Zero defaults; negative disables.
	InvestigationRoundLimit int
	BashJobs                tools.BashJobOptions
	ReasoningEffort         ReasoningEffort
	ServiceTier             string
	Trace                   *apptrace.Recorder
}

type Agent struct {
	readOnly           bool
	webSearchAvailable func() bool

	turnID                  string
	messageSink             turn.Sink
	taskRelation            turn.Relation
	taskStore               taskstate.Store
	task                    *taskstate.State
	client                  ChatCompletionClient
	model                   string
	apiType                 APIType
	logWriter               io.Writer
	systemPrompt            string
	prompt                  PromptSnapshot
	toolDefinitions         []tools.Definition
	functions               map[string]tools.Function
	recorder                MessageRecorder
	checkpointSaver         ContextCheckpointRecorder
	stream                  bool
	workspaceRoot           string
	progressWriter          io.Writer
	tokenSink               io.Writer
	toolEventSink           ToolEventSink
	toolEventSeq            atomic.Uint64
	contextConfig           ContextConfig
	contextUsageMu          sync.Mutex
	promptUsage             promptUsageBaseline
	stageConfig             StageConfig
	investigationRoundLimit int
	bashJobOptions          tools.BashJobOptions
	reasoningEffort         ReasoningEffort
	serviceTier             string
	trace                   *apptrace.Recorder
}

func New(client ChatCompletionClient, model string, logWriter io.Writer) *Agent {
	return NewWithOptions(client, model, Options{LogWriter: logWriter})
}

func NewWithOptions(client ChatCompletionClient, model string, options Options) *Agent {
	model = EffectiveModel(model)
	searchClient, _ := client.(nativeWebSearcher)

	logWriter := synchronizeLogWriter(options.LogWriter)
	progressWriter := synchronizeLogWriter(options.ProgressWriter)
	tokenSink := synchronizeLogWriter(options.TokenSink)

	prompt := options.Prompt
	if strings.TrimSpace(prompt.Stable) == "" {
		prompt.Stable = options.SystemPrompt
	}
	prompt = NewPromptSnapshot(prompt.Stable, prompt.SessionContext, model, options.APIType)
	systemPrompt := prompt.Combined()
	if client != nil && options.Trace != nil {
		client = &instrumentedClient{inner: client, logWriter: logWriter, progressWriter: progressWriter, trace: options.Trace, stableHash: prompt.StableHash}
	} else {
		client = instrumentChatCompletionClient(client, logWriter, progressWriter)
	}
	client = instrumentGenerationMetrics(client)

	definitions := options.ToolDefinitions
	if definitions == nil {
		definitions = tools.Definitions()
	} else {
		definitions = cloneDefinitions(definitions)
	}

	functions := options.Functions
	if functions == nil {
		functions = tools.Registry()
	} else {
		functions = cloneFunctionMap(functions)
	}

	contextConfig := options.Context
	contextConfig = normalizeContextConfig(contextConfig)

	var checkpointSaver ContextCheckpointRecorder
	if saver, ok := options.Recorder.(ContextCheckpointRecorder); ok {
		checkpointSaver = saver
	}

	app := &Agent{readOnly: options.ReadOnly,
		turnID: options.TurnID, messageSink: options.MessageSink, taskRelation: options.TaskRelation,
		taskStore:               options.TaskStore,
		client:                  client,
		model:                   model,
		apiType:                 NormalizeAPIType(string(options.APIType)),
		logWriter:               logWriter,
		progressWriter:          progressWriter,
		systemPrompt:            systemPrompt,
		prompt:                  prompt,
		toolDefinitions:         definitions,
		functions:               functions,
		recorder:                options.Recorder,
		checkpointSaver:         checkpointSaver,
		stream:                  options.Stream,
		workspaceRoot:           options.WorkspaceRoot,
		tokenSink:               tokenSink,
		toolEventSink:           options.ToolEventSink,
		contextConfig:           contextConfig,
		stageConfig:             normalizeStageConfig(options.Stage),
		investigationRoundLimit: investigationRoundLimit(options.InvestigationRoundLimit),
		bashJobOptions:          options.BashJobs,
		reasoningEffort:         options.ReasoningEffort,
		serviceTier:             options.ServiceTier,
		trace:                   options.Trace,
	}
	if options.EnableNativeWebSearch || (options.ToolDefinitions == nil && options.Functions == nil) {
		app.installNativeWebSearch(searchClient)
	}
	app.installTaskTool()
	return app
}

func normalizeStageConfig(config StageConfig) StageConfig {
	if config.DuplicateCallLimit <= 0 {
		config.DuplicateCallLimit = 4
	}
	if config.RepeatedFailureLimit <= 0 {
		config.RepeatedFailureLimit = 3
	}
	return config
}

func (a *Agent) Run(ctx context.Context, userMessage string, maxIterations int) (string, error) {
	messages := append(a.prompt.Messages(), map[string]any{"role": "user", "content": userMessage})
	if err := a.recordMessages(messages...); err != nil {
		return "", err
	}
	return a.RunConversation(ctx, messages, maxIterations)
}

func (a *Agent) RunConversation(ctx context.Context, messages []map[string]any, maxIterations int) (string, error) {
	result, err := a.RunTurn(ctx, messages, maxIterations)
	return result.Reply, err
}

func (a *Agent) RunConversationTurn(ctx context.Context, messages []map[string]any, maxIterations int) (string, []map[string]any, error) {
	result, err := a.RunTurn(ctx, messages, maxIterations)
	return result.Reply, result.Messages, err
}

func (a *Agent) RunConversationTurnWithMetrics(ctx context.Context, messages []map[string]any, maxIterations int) (string, []map[string]any, TurnGenerationMetrics, error) {
	result, err := a.RunTurn(ctx, messages, maxIterations)
	return result.Reply, result.Messages, result.Generation, err
}

func (a *Agent) runConversation(ctx context.Context, messages []map[string]any, maxIterations int) (result string, updatedMessages []map[string]any, err error) {
	ctx, continuations := continuationContext(ctx)
	inputs := turn.Inputs(ctx)
	if inputs != nil {
		defer inputs.Close()
	}
	if a.taskStore != nil {
		a.task, err = a.taskStore.LoadTaskState()
		if err != nil {
			a.logf("[Task] could not load progress: %v; continuing without a saved task\n", err)
			a.task, err = nil, nil
		}
		visibleTask := a.task
		if visibleTask != nil && (visibleTask.Status == "completed" || visibleTask.Status == "cancelled") {
			visibleTask = nil
		}
		turnRun(ctx).emitTask(visibleTask)
	}
	messages = ensurePromptSnapshotMessages(messages, a.prompt)
	startedAt := time.Now()
	updatedMessages = messages
	if maxIterations <= 0 {
		maxIterations = DefaultMaxIterations
	}

	actualIterations := 0
	explorationCtx := ctx
	cancelExploration := func() {}
	if a.stageConfig.Timeout > 0 {
		explorationCtx, cancelExploration = context.WithTimeout(ctx, a.stageConfig.Timeout)
	}
	defer cancelExploration()
	loopGuard := newLoopGuard(a.stageConfig)
	loopGuard.investigation.limit = a.investigationRoundLimit
	truncatedToolRecoveries := 0
	emptyFinalRecoveries := 0
	var reviewTail []map[string]any
	defer func() {
		logTurnTiming(a.logWriter, actualIterations, time.Since(startedAt), err)
	}()

	for iteration := 0; iteration < maxIterations; iteration++ {
		// Parent cancellation always wins over a stage boundary. A checkpoint is
		// meaningful only when the stage's own budget expired, not when the caller
		// stopped the whole turn or the server is shutting down.
		if parentErr := ctx.Err(); parentErr != nil {
			return "", updatedMessages, parentErr
		}
		if reason := a.stageBoundaryReason(iteration, explorationCtx); reason != "" {
			return a.finishStageCheckpoint(ctx, updatedMessages, reason, actualIterations)
		}
		if inputs != nil {
			pending := inputs.TakeSteering()
			if len(pending) > 0 {
				reviewTail = nil
				loopGuard.investigation.reset()
			}
			messages, err = a.appendTurnInputs(ctx, messages, pending, false)
			updatedMessages = messages
			if err != nil {
				return "", updatedMessages, err
			}
		}
		messages, err = a.deliverFinishedBashJobs(ctx, messages)
		updatedMessages = messages
		if err != nil {
			return "", updatedMessages, err
		}
		actualIterations = iteration + 1
		if a.stageConfig.ImmediateProgress {
			a.writeStageProgress(selectModelProgressMessage(modelProgressMessages))
		}
		definitions := loopGuard.filterDefinitions(a.toolDefinitionsForRun())
		completionOptions := ChatCompletionOptions{ReasoningEffort: a.reasoningEffort, ServiceTier: a.serviceTier}
		completionOptions.PromptCache = buildPromptCacheOptions(a.apiType, a.model, a.prompt, definitions, completionOptions)
		requestMessages, history, budgetErr := a.buildTurnRequest(explorationCtx, messages, definitions, completionOptions, reviewTail)
		if budgetErr != nil {
			return "", updatedMessages, budgetErr
		}
		reviewTail = nil
		if recordErr := a.recordRequestTaskContext(messages, history); recordErr != nil {
			return "", updatedMessages, recordErr
		}
		messages = history
		updatedMessages = messages
		var (
			message    AssistantMessage
			requestErr error
		)
		state := turnRun(ctx)
		itemID := state.newItem()
		var streamedText strings.Builder
		if a.stream {
			onChunk := func(chunk string) {
				streamedText.WriteString(chunk)
				state.emit(itemID, "message.updated", "draft", streamedText.String())
				if a.messageSink != nil {
					return
				}
				sink := a.tokenSink
				if sink == nil {
					sink = a.logWriter
				}
				if sink != nil {
					_, _ = io.WriteString(sink, chunk)
				}
			}
			streamCtx := withStreamRetryObserver(explorationCtx, func() {
				if streamedText.Len() == 0 {
					return // Nothing visible to retract.
				}
				streamedText.Reset()
				state.emit(itemID, "message.updated", "draft", "")
				if a.messageSink == nil {
					sink := a.tokenSink
					if sink == nil {
						sink = a.logWriter
					}
					if sink != nil {
						_, _ = io.WriteString(sink, "\n\n[上游请求中断，正在重试；以下为重新生成的回复]\n\n")
					}
				}
			})
			if client, ok := a.client.(chatCompletionStreamOptionsClient); ok {
				message, requestErr = client.CreateChatCompletionStreamWithOptions(streamCtx, a.model, requestMessages, definitions, completionOptions, onChunk)
			} else {
				message, requestErr = a.client.CreateChatCompletionStream(streamCtx, a.model, requestMessages, definitions, onChunk)
			}
		} else if client, ok := a.client.(chatCompletionOptionsClient); ok {
			message, requestErr = client.CreateChatCompletionWithOptions(explorationCtx, a.model, requestMessages, definitions, completionOptions)
		} else {
			message, requestErr = a.client.CreateChatCompletion(explorationCtx, a.model, requestMessages, definitions)
		}
		a.rememberServerPromptUsage(requestMessages, definitions, completionOptions, message.Usage.PromptTokens)
		if requestErr == nil {
			requestErr = ctx.Err()
		}
		if requestErr == nil && strings.EqualFold(message.Completion.StopReason, "incomplete") && !message.Completion.OutputTruncated {
			requestErr = fmt.Errorf("model response incomplete: %s", firstNonBlank(message.Completion.IncompleteReason, "unspecified reason"))
		}
		if requestErr != nil {
			partial := firstNonBlank(streamedText.String(), contentText(message.Content))
			if strings.TrimSpace(partial) != "" {
				// Only preserve visible text, never incomplete or unexecuted tool calls.
				text := "[未完成的回复：生成过程中断，以下内容仅为已收到的部分，不代表任务已完成。]\n\n" + partial
				draft := map[string]any{"role": "assistant", "content": text, "phase": "commentary"}
				updatedMessages = append(updatedMessages, draft)
				if saveErr := a.recordMessages(draft); saveErr != nil {
					return "", updatedMessages, errors.Join(requestErr, fmt.Errorf("save interrupted reply: %w", saveErr))
				}
				state.emit(itemID, "message.updated", "interrupted", text)
			}
			if errors.Is(requestErr, context.DeadlineExceeded) && ctx.Err() == nil && a.stageConfig.Timeout > 0 {
				return a.finishStageCheckpoint(ctx, updatedMessages, "stage time budget reached", actualIterations)
			}
			return "", updatedMessages, requestErr
		}
		message.normalizeInlineToolCalls()
		truncatedToolBatch := message.Completion.OutputTruncated && len(message.ToolCalls) > 0
		recoveredToolCalls := false
		if truncatedToolBatch {
			message.ToolCalls = replayableToolCalls(message.ToolCalls)
		} else {
			message.ToolCalls, recoveredToolCalls = recoverConcatenatedToolCalls(message.ToolCalls)
			if recoveredToolCalls {
				a.logf("[Agent] Split concatenated tool arguments into separate tool calls; executing batch sequentially\n")
			}
		}

		requestMessage := message.RequestMessage()
		// Final candidates remain private until the delivery checks have settled.
		// A crash during review must never turn a draft into the last accepted reply.
		continuation := ""
		if len(message.ToolCalls) == 0 && !truncatedToolBatch {
			continuation = a.continuationReason(ctx, message)
		}
		candidate := len(message.ToolCalls) == 0 && !truncatedToolBatch && message.Content != nil && strings.TrimSpace(message.FinalContent()) != "" && continuation == ""
		if !candidate {
			updatedMessages = append(updatedMessages, requestMessage)
			if err := a.recordMessages(requestMessage); err != nil {
				return "", updatedMessages, err
			}
			messages = updatedMessages
		}

		if !candidate && (!a.stream || len(message.ToolCalls) > 0) {
			a.logf("[Agent] %s\n", message.DisplayContent())
		}
		if truncatedToolBatch {
			state.emit(itemID, "message.completed", "commentary", contentText(message.Content))
			truncatedToolRecoveries++
			var recoveryErr error
			updatedMessages, recoveryErr = a.appendTruncatedToolRecovery(updatedMessages, message.ToolCalls, truncatedToolRecoveries)
			messages = updatedMessages
			if recoveryErr != nil {
				return "", updatedMessages, recoveryErr
			}
			if truncatedToolRecoveries > maxTruncatedToolRecoveries {
				setTurnStop(ctx, turn.Blocked, "tool_output_truncated")
				return a.finishWithText(ctx, updatedMessages, truncatedToolRecoveryStoppedMessage)
			}
			continue
		}
		truncatedToolRecoveries = 0
		if len(message.ToolCalls) == 0 {
			canContinue := iteration+1 < maxIterations && a.stageBoundaryReason(iteration+1, explorationCtx) == ""
			// A candidate followed by another input is commentary, regardless
			// of whether that input arrived before or during review.
			mergeInput := func(pending []turn.Input, text string) error {
				if candidate {
					requestMessage["phase"] = "commentary"
					if err := a.recordMessages(requestMessage); err != nil {
						inputs.Restore(pending)
						return err
					}
					updatedMessages = append(updatedMessages, requestMessage)
				}
				state.emit(itemID, "message.completed", "commentary", text)
				loopGuard.investigation.reset()
				next, mergeErr := a.appendTurnInputs(ctx, updatedMessages, pending, true)
				messages, updatedMessages = next, next
				return mergeErr
			}
			if inputs != nil && canContinue {
				if pending := inputs.TakeSteering(); len(pending) > 0 {
					if err := mergeInput(pending, contentText(message.Content)); err != nil {
						return "", updatedMessages, err
					}
					continue
				}
			}
			if reason := continuation; reason != "" {
				if strings.TrimSpace(message.FinalContent()) != "" {
					emptyFinalRecoveries = 0
				}
				state.emit(itemID, "message.completed", "commentary", contentText(message.Content))
				reason = continuations.recoveryPrompt(reason)
				a.writeProgress("任务尚未完成，继续执行与验证。")
				updatedMessages, err = a.appendContinuation(updatedMessages, reason)
				messages = updatedMessages
				if err != nil {
					return "", updatedMessages, err
				}
				continue
			}
			finalContent := message.FinalContent()
			if message.Content != nil && strings.TrimSpace(finalContent) != "" {
				var reviewErr error
				if state.canAcceptFollowUp() && (!a.readOnly || len(deliveryOutputs(state.deliveryInputs())) == 0) {
					var fileFailure, reviewFeedback string
					if outputErr := a.checkRequestedOutputFiles(explorationCtx); outputErr != nil {
						if errors.Is(outputErr, errOutputCheckLimit) {
							reviewErr = outputErr
						} else {
							fileFailure = "交付文件检查未通过，任务尚未完成：" + outputErr.Error()
							state.noteFileFailure(outputErr)
						}
					} else {
						state.fileFailures = 0
						reviewFeedback, reviewErr = a.reviewDelivery(explorationCtx, finalContent)
					}
					if err := ctx.Err(); err != nil {
						state.emit(itemID, "message.completed", "commentary", "")
						return "", updatedMessages, errors.Join(err, a.auditCandidate(state, itemID, "interrupted", requestMessage))
					}
					if explorationCtx.Err() != nil {
						if err := a.auditCandidate(state, itemID, "interrupted", requestMessage); err != nil {
							return "", updatedMessages, err
						}
						state.emit(itemID, "message.completed", "commentary", "")
						return a.finishStageCheckpoint(ctx, updatedMessages, a.stageBoundaryReason(iteration+1, explorationCtx), actualIterations)
					}
					if fileFailure != "" || reviewFeedback != "" {
						state.rejectedItem = itemID
						if err := a.auditCandidate(state, itemID, "rejected", requestMessage); err != nil {
							return "", updatedMessages, err
						}
						state.emit(itemID, "message.completed", "commentary", "")
						stopReply, progress := fileFailure, fileFailure
						if reviewFeedback != "" {
							reviewTail = []map[string]any{requestMessage, {"role": "developer", "content": reviewFeedback}}
							stopReply = "已达到本轮执行上限，部分任务要求尚未确认完成。"
							progress = "正在补充核验交付结果…"
						} else {
							updatedMessages, err = a.appendContinuation(updatedMessages, fileFailure)
							if err != nil {
								return "", updatedMessages, err
							}
						}
						messages = updatedMessages
						if reason := a.stageBoundaryReason(iteration+1, explorationCtx); reason != "" {
							return a.finishStageCheckpoint(ctx, updatedMessages, reason, actualIterations)
						}
						limitReason := ""
						switch {
						case iteration+1 >= maxIterations:
							limitReason = "max_iterations"
						case state.fileFailures >= a.stageConfig.RepeatedFailureLimit:
							limitReason = "delivery_file_limit"
						case state.reviewFailures >= a.stageConfig.RepeatedFailureLimit:
							limitReason = "delivery_review_limit"
						}
						if limitReason != "" {
							setTurnStop(ctx, turn.BudgetLimited, limitReason)
							return a.finishWithText(ctx, updatedMessages, stopReply)
						}
						a.writeProgress(progress)
						continue
					}
				}
				if inputs != nil && canContinue && state.canAcceptFollowUp() {
					if pending := inputs.Finish(); len(pending) > 0 {
						if err := mergeInput(pending, finalContent); err != nil {
							return "", updatedMessages, err
						}
						continue
					}
				}
				if candidate {
					if !a.stream {
						a.logf("[Agent] %s\n", message.DisplayContent())
					}
					if err := a.recordFinal(state, itemID, "", requestMessage); err != nil {
						return "", updatedMessages, err
					}
					updatedMessages = append(updatedMessages, requestMessage)
				}
				if state != nil {
					state.finalItem = itemID
					if reviewErr != nil {
						// The reviewer failed, not the user's task. Keep the
						// original reply and flag the missing verification.
						state.outcome.Reason = "delivery_review_unavailable"
						state.outcome.Notice = "自动交付复核未完成（" + reviewErr.Error() + "），结果未经复核。"
						a.writeProgress(state.outcome.Notice)
					}
				}
				return finalContent, updatedMessages, nil
			}

			state.emit(itemID, "message.completed", "commentary", "")
			emptyFinalRecoveries++
			a.logf("[EmptyFinalResponse] attempt=%d stop_reason=%q incomplete_reason=%q truncated=%t phase=%q response_items=%d output_tokens=%d reasoning_tokens=%d diagnostics=%s\n",
				emptyFinalRecoveries, message.Completion.StopReason, message.Completion.IncompleteReason,
				message.Completion.OutputTruncated, message.Phase, len(message.ResponseItems),
				message.Usage.CompletionTokens, message.Usage.ReasoningTokens, message.ResponseDiagnostics)
			if emptyFinalRecoveries > maxEmptyFinalRecoveries {
				return "", updatedMessages, fmt.Errorf("%w after %d consecutive attempts", errEmptyFinalResponse, emptyFinalRecoveries)
			}
			a.writeStageProgress(fmt.Sprintf("Retrying empty final response (%d/%d)", emptyFinalRecoveries, maxEmptyFinalRecoveries))
			updatedMessages, err = a.appendEmptyFinalRecovery(updatedMessages, continuations.recoveryPrompt(emptyFinalRecoveryPrompt))
			messages = updatedMessages
			if err != nil {
				return "", updatedMessages, err
			}
			continue
		}
		state.emit(itemID, "message.completed", "commentary", contentText(message.Content))
		emptyFinalRecoveries = 0
		if !a.stageConfig.ImmediateProgress {
			a.writeStageProgress(fmt.Sprintf("Analyzing tool requests in iteration %d", actualIterations))
		}

		// Some tools recurse or mutate state that later tool calls may depend on, so
		// a turn containing them runs sequentially. A turn of only independent tools
		// runs concurrently and appends results in the original order.
		guardAction := loopGuardAction{}
		loopGuard.investigation.beginRound()
		var batchImages []tools.ToolImage
		var parallel []toolResult
		if !recoveredToolCalls && len(message.ToolCalls) > 1 && !a.hasSpecialToolCalls(message.ToolCalls) {
			parallel = a.runReadBatch(explorationCtx, message.ToolCalls)
		}
		recoveredSuccesses := map[string]bool{}
		for i, call := range message.ToolCalls {
			var item toolResult
			switch {
			case parallel != nil:
				item = parallel[i]
			case guardAction.checkpointReason != "" && !recoveredToolCalls && ctx.Err() == nil:
				item.content = "Error: skipped after loop protection stopped this batch"
				a.emitToolResult(call, item.content, 0, true)
			default:
				_, item.content, item.images = a.runRegularToolCallWithImages(explorationCtx, call)
			}
			batchImages = append(batchImages, item.images...)
			continuations.observe(call, item.content)
			var action loopGuardAction
			if recoveredToolCalls {
				action = loopGuard.observeRecoveredTool(call, item.content, recoveredSuccesses)
			} else {
				action = loopGuard.observeTool(call, item.content)
			}
			if action.recoveryPrompt != "" {
				item.content += "\n\nRecovery instruction: " + action.recoveryPrompt
			}
			updatedMessages, err = a.appendToolMessage(updatedMessages, call.ID, item.content)
			messages = updatedMessages
			if err != nil {
				return "", updatedMessages, err
			}
			guardAction = guardAction.merge(action)
		}
		updatedMessages, err = a.appendToolImages(updatedMessages, batchImages)
		messages = updatedMessages
		if err != nil {
			return "", updatedMessages, err
		}
		if err := ctx.Err(); err != nil {
			return "", updatedMessages, err
		}
		if guardAction.checkpointReason != "" {
			setTurnStop(ctx, turn.Blocked, guardAction.checkpointReason)
			return a.finishStageCheckpoint(ctx, updatedMessages, guardAction.checkpointReason, actualIterations)
		}
		if prompt := loopGuard.investigation.finishRound(); prompt != "" {
			updatedMessages, err = a.appendContinuation(updatedMessages, prompt)
			messages = updatedMessages
			if err != nil {
				return "", updatedMessages, err
			}
			a.writeStageProgress("调查已持续多轮，已提示模型收敛并推进下一步。")
		}
		if guardAction.recoveryPrompt != "" && loopGuard.taskUpdateStall >= taskUpdateRecoveryThreshold {
			a.writeStageProgress("Recovering from a no-progress tool loop")
		}
		a.writeStageProgress(fmt.Sprintf("Completed analysis iteration %d", actualIterations))
	}

	if a.stageConfig.MaxIterations > 0 || a.stageConfig.Timeout > 0 || a.stageConfig.LoopProtection {
		return a.finishStageCheckpoint(ctx, updatedMessages, fmt.Sprintf("maximum turn iterations reached (%d)", maxIterations), actualIterations)
	}
	setTurnStop(ctx, turn.BudgetLimited, "max_iterations")
	return a.finishWithText(ctx, updatedMessages, fmt.Sprintf("Agent stopped: reached maximum of %d iterations without completing.", maxIterations))
}

func (a *Agent) recordMessages(messages ...map[string]any) error {
	if a.recorder == nil {
		return nil
	}
	for _, message := range messages {
		if err := a.recorder.RecordMessage(message); err != nil {
			return err
		}
	}
	return nil
}

func cloneDefinitions(definitions []tools.Definition) []tools.Definition {
	cloned := make([]tools.Definition, len(definitions))
	copy(cloned, definitions)
	return cloned
}

func cloneFunctionMap(functions map[string]tools.Function) map[string]tools.Function {
	cloned := make(map[string]tools.Function, len(functions))
	for name, function := range functions {
		cloned[name] = function
	}
	return cloned
}

func duplicateMessages(messages []map[string]any) []map[string]any {
	cloned := make([]map[string]any, len(messages))
	for index, message := range messages {
		copyMessage := make(map[string]any, len(message))
		for key, value := range message {
			copyMessage[key] = value
		}
		cloned[index] = copyMessage
	}
	return cloned
}

func (a *Agent) logf(format string, arguments ...any) {
	if a.logWriter == nil {
		return
	}
	fmt.Fprintf(a.logWriter, format, arguments...)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (a *Agent) writeProgress(text string) {
	if a.progressWriter == nil {
		return
	}
	if strings.TrimSpace(text) == "" {
		return
	}
	_, _ = io.WriteString(a.progressWriter, text+"\n")
}

func (a *Agent) writeStageProgress(text string) {
	if !a.stageConfig.EmitProgress {
		return
	}
	if a.stageConfig.MaxIterations <= 0 && a.stageConfig.Timeout <= 0 && !a.stageConfig.LoopProtection {
		return
	}
	a.writeProgress(text)
}
