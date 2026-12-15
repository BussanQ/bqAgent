package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"bqagent/internal/turn"
)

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

// AgentLoop owns only per-turn scheduling state. It never updates session
// metadata or closes a trace. The loop carries exactly one history between steps.
type AgentLoop struct {
	agent          *Agent
	inputs         *turn.InputQueue
	guard          *loopGuard
	continuations  *continuationGuard
	maxIterations  int
	iteration      int
	truncatedTools int
	provider       Provider
	context        ContextManager
	tools          ToolExecutor
	review         DeliveryReview
}

type iterationResult struct {
	history []map[string]any
	reply   string
	err     error
	done    bool
}

func nextIteration(history []map[string]any) iterationResult {
	return iterationResult{history: history}
}

func endIteration(reply string, history []map[string]any, err error) iterationResult {
	return iterationResult{history: history, reply: reply, err: err, done: true}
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

	loop := AgentLoop{
		agent: a, inputs: inputs, guard: loopGuard, continuations: continuations, maxIterations: maxIterations,
		provider: Provider{agent: a}, context: ContextManager{agent: a},
		tools: ToolExecutor{agent: a, guard: loopGuard, continuations: continuations},
	}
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

		messages, err = loop.beforeIteration(ctx, messages)
		if err != nil {
			return "", messages, err
		}
		actualIterations = iteration + 1
		loop.iteration = actualIterations
		result := loop.step(ctx, explorationCtx, messages)
		if result.done {
			return result.reply, result.history, result.err
		}
		messages, updatedMessages = result.history, result.history
	}

	if a.stageConfig.MaxIterations > 0 || a.stageConfig.Timeout > 0 || a.stageConfig.LoopProtection {
		return a.finishStageCheckpoint(ctx, updatedMessages, fmt.Sprintf("maximum turn iterations reached (%d)", maxIterations), actualIterations)
	}
	setTurnStop(ctx, turn.BudgetLimited, "max_iterations")
	return a.finishWithText(ctx, updatedMessages, fmt.Sprintf("Agent stopped: reached maximum of %d iterations without completing.", maxIterations))
}

func (loop *AgentLoop) beforeIteration(ctx context.Context, messages []map[string]any) ([]map[string]any, error) {
	if loop.inputs != nil {
		pending := loop.inputs.TakeSteering()
		if len(pending) > 0 {
			loop.review.tail = nil
			loop.guard.investigation.reset()
		}
		var err error
		messages, err = loop.agent.appendTurnInputs(ctx, messages, pending, false)
		if err != nil {
			return messages, err
		}
	}
	return loop.agent.deliverFinishedBashJobs(ctx, messages)
}

func (loop *AgentLoop) step(ctx, explorationCtx context.Context, messages []map[string]any) iterationResult {
	a := loop.agent
	if loop.iteration == 1 && len(messages) > 0 {
		last := messages[len(messages)-1]
		if text, ok := last["content"].(string); ok && isUserInputMessage(last) {
			if reply := a.runtimeAnswer(text); reply != "" {
				return loop.answerRuntimeQuery(ctx, explorationCtx, messages, reply)
			}
			if path := directReadPath(text); path != "" && a.hasTool("read_file") {
				result := loop.tools.readKnownFile(ctx, explorationCtx, messages, path)
				if result.done {
					return result
				}
				messages = result.history
			}
		}
	}
	if a.stageConfig.ImmediateProgress {
		a.writeStageProgress(selectModelProgressMessage(modelProgressMessages))
	}

	request, history, err := loop.context.prepare(explorationCtx, messages, loop.guard, loop.review.tail)
	if err != nil {
		return endIteration("", messages, err)
	}
	loop.review.tail = nil
	state := turnRun(ctx)
	itemID := state.newItem()
	message, partial, requestErr := loop.provider.complete(ctx, explorationCtx, state, itemID, request)
	if requestErr != nil {
		return loop.interrupted(ctx, state, itemID, history, partial, requestErr)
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
		history = append(history, requestMessage)
		if err := a.recordMessages(requestMessage); err != nil {
			return endIteration("", history, err)
		}
		if !a.stream || len(message.ToolCalls) > 0 {
			a.logf("[Agent] %s\n", message.DisplayContent())
		}
	}
	if truncatedToolBatch {
		state.emit(itemID, "message.completed", "commentary", contentText(message.Content))
		loop.truncatedTools++
		history, err = a.appendTruncatedToolRecovery(history, message.ToolCalls, loop.truncatedTools)
		if err != nil {
			return endIteration("", history, err)
		}
		if loop.truncatedTools > maxTruncatedToolRecoveries {
			setTurnStop(ctx, turn.Blocked, "tool_output_truncated")
			return endIteration(a.finishWithText(ctx, history, truncatedToolRecoveryStoppedMessage))
		}
		return nextIteration(history)
	}
	loop.truncatedTools = 0
	if len(message.ToolCalls) == 0 {
		return loop.review.consider(ctx, explorationCtx, loop, history, answerCandidate{message: message, row: requestMessage, id: itemID, pending: candidate, continuation: continuation})
	}
	state.emit(itemID, "message.completed", "commentary", contentText(message.Content))
	loop.review.emptyFinals = 0
	return loop.tools.execute(ctx, explorationCtx, loop.iteration, history, message.ToolCalls, recoveredToolCalls)
}

func (loop *AgentLoop) interrupted(ctx context.Context, state *runState, itemID string, updatedMessages []map[string]any, partial string, requestErr error) iterationResult {
	a := loop.agent
	if strings.TrimSpace(partial) != "" {
		// Only preserve visible text, never incomplete or unexecuted tool calls.
		text := "[未完成的回复：生成过程中断，以下内容仅为已收到的部分，不代表任务已完成。]\n\n" + partial
		draft := map[string]any{"role": "assistant", "content": text, "phase": "commentary"}
		updatedMessages = append(updatedMessages, draft)
		if saveErr := a.recordMessages(draft); saveErr != nil {
			return endIteration("", updatedMessages, errors.Join(requestErr, fmt.Errorf("save interrupted reply: %w", saveErr)))
		}
		state.emit(itemID, "message.updated", "interrupted", text)
	}
	if errors.Is(requestErr, context.DeadlineExceeded) && ctx.Err() == nil && a.stageConfig.Timeout > 0 {
		return endIteration(a.finishStageCheckpoint(ctx, updatedMessages, "stage time budget reached", loop.iteration))
	}
	return endIteration("", updatedMessages, requestErr)
}
