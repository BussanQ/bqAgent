package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

// ToolExecutor schedules a batch, preserves provider order, and applies
// loop protection to the same observed results used for model history.
type ToolExecutor struct {
	agent              *Agent
	guard              *loopGuard
	continuations      *continuationGuard
	missingFilePattern string // only set for a direct, single-file read
}

func (executor ToolExecutor) execute(ctx, explorationCtx context.Context, actualIterations int, updatedMessages []map[string]any, calls []ToolCall, recoveredToolCalls bool) iterationResult {
	a, loopGuard, continuations := executor.agent, executor.guard, executor.continuations
	var err error
	if !a.stageConfig.ImmediateProgress {
		a.writeStageProgress(fmt.Sprintf("Analyzing tool requests in iteration %d", actualIterations))
	}

	// Some tools recurse or mutate state that later tool calls may depend on, so
	// a turn containing them runs sequentially. A turn of only independent tools
	// runs concurrently and appends results in the original order.
	guardAction := loopGuardAction{}
	loopGuard.investigation.beginRound()
	var batchImages []tools.ToolImage
	var searchMissing bool
	var parallel []toolResult
	if !recoveredToolCalls && len(calls) > 1 && !a.hasSpecialToolCalls(calls) {
		parallel = a.runReadBatch(explorationCtx, calls)
	}
	recoveredSuccesses := map[string]bool{}
	for i, call := range calls {
		var item toolResult
		switch {
		case parallel != nil:
			item = parallel[i]
		case guardAction.checkpointReason != "" && !recoveredToolCalls && ctx.Err() == nil:
			item.content = "Error: skipped after loop protection stopped this batch"
			a.emitToolResult(call, item.content, 0, true)
		default:
			item = a.runRegularToolCallWithImages(explorationCtx, call)
			searchMissing = executor.missingFilePattern != "" && errors.Is(item.err, fs.ErrNotExist)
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
		if err != nil {
			return endIteration("", updatedMessages, err)
		}
		guardAction = guardAction.merge(action)
	}
	updatedMessages, err = a.appendToolImages(updatedMessages, batchImages)
	if err != nil {
		return endIteration("", updatedMessages, err)
	}
	if err := ctx.Err(); err != nil {
		return endIteration("", updatedMessages, err)
	}
	if guardAction.checkpointReason != "" {
		setTurnStop(ctx, turn.Blocked, guardAction.checkpointReason)
		return endIteration(a.finishStageCheckpoint(ctx, updatedMessages, guardAction.checkpointReason, actualIterations))
	}
	if prompt := loopGuard.investigation.finishRound(); prompt != "" {
		updatedMessages, err = a.appendContinuation(updatedMessages, prompt)
		if err != nil {
			return endIteration("", updatedMessages, err)
		}
		a.writeStageProgress("调查已持续多轮，已提示模型收敛并推进下一步。")
	}
	if guardAction.recoveryPrompt != "" && loopGuard.taskUpdateStall >= taskUpdateRecoveryThreshold {
		a.writeStageProgress("Recovering from a no-progress tool loop")
	}
	a.writeStageProgress(fmt.Sprintf("Completed analysis iteration %d", actualIterations))

	if searchMissing && explorationCtx.Err() == nil {
		pattern := executor.missingFilePattern
		executor.missingFilePattern = ""
		return executor.initialTool(ctx, explorationCtx, updatedMessages, "glob", "pattern", pattern)
	}
	return nextIteration(updatedMessages)
}
