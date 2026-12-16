package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"bqagent/internal/turn"
)

type answerCandidate struct {
	message      AssistantMessage
	row          map[string]any
	id           string
	pending      bool
	continuation string
}

func (loop *AgentLoop) considerAnswer(ctx, explorationCtx context.Context, updatedMessages []map[string]any, answer answerCandidate) iterationResult {
	a, state, inputs := loop.agent, turnRun(ctx), loop.inputs
	message, requestMessage, itemID, candidate, continuation := answer.message, answer.row, answer.id, answer.pending, answer.continuation
	canContinue := loop.iteration < loop.maxIterations && a.stageBoundaryReason(loop.iteration, explorationCtx) == ""
	var err error
	// A candidate followed by another input becomes commentary.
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
		loop.guard.investigation.reset()
		next, mergeErr := a.appendTurnInputs(ctx, updatedMessages, pending, true)
		updatedMessages = next
		return mergeErr
	}
	if inputs != nil && canContinue {
		if pending := inputs.TakeSteering(); len(pending) > 0 {
			if err := mergeInput(pending, contentText(message.Content)); err != nil {
				return endIteration("", updatedMessages, err)
			}
			return nextIteration(updatedMessages)
		}
	}
	if reason := continuation; reason != "" {
		if strings.TrimSpace(message.FinalContent()) != "" {
			loop.emptyFinals = 0
		}
		state.emit(itemID, "message.completed", "commentary", contentText(message.Content))
		reason = loop.continuations.recoveryPrompt(reason)
		a.writeProgress("任务尚未完成，继续执行与验证。")
		updatedMessages, err = a.appendContinuation(updatedMessages, reason)
		if err != nil {
			return endIteration("", updatedMessages, err)
		}
		return nextIteration(updatedMessages)
	}
	finalContent := message.FinalContent()
	if message.Content != nil && strings.TrimSpace(finalContent) != "" {
		var outputErr error
		if state.canAcceptFollowUp() {
			outputErr = a.checkRequestedOutputFiles(explorationCtx)
			if err := ctx.Err(); err != nil {
				state.emit(itemID, "message.completed", "commentary", "")
				return endIteration("", updatedMessages, errors.Join(err, a.auditCandidate(state, itemID, "interrupted", requestMessage)))
			}
			if explorationCtx.Err() != nil {
				if err := a.auditCandidate(state, itemID, "interrupted", requestMessage); err != nil {
					return endIteration("", updatedMessages, err)
				}
				state.emit(itemID, "message.completed", "commentary", "")
				return endIteration(a.finishStageCheckpoint(ctx, updatedMessages, a.stageBoundaryReason(loop.iteration, explorationCtx), loop.iteration))
			}
			if outputErr != nil && !errors.Is(outputErr, errOutputCheckLimit) {
				return loop.rejectOutput(ctx, explorationCtx, updatedMessages, answer, outputErr)
			}
			if state != nil {
				state.fileFailures = 0
			}
		}
		if inputs != nil && canContinue && state.canAcceptFollowUp() {
			if pending := inputs.Finish(); len(pending) > 0 {
				if err := mergeInput(pending, finalContent); err != nil {
					return endIteration("", updatedMessages, err)
				}
				return nextIteration(updatedMessages)
			}
		}
		if candidate {
			if !a.stream {
				a.logf("[Agent] %s\n", message.DisplayContent())
			}
			if err := a.recordFinal(state, itemID, requestMessage); err != nil {
				return endIteration("", updatedMessages, err)
			}
			updatedMessages = append(updatedMessages, requestMessage)
		}
		if state != nil {
			state.finalItem = itemID
			if outputErr != nil {
				state.outcome.Reason = "output_check_limit"
				state.outcome.Notice = "交付文件超出格式检查上限，未验证文件格式（" + outputErr.Error() + "）。"
				a.writeProgress(state.outcome.Notice)
			}
		}
		return endIteration(finalContent, updatedMessages, nil)
	}

	state.emit(itemID, "message.completed", "commentary", "")
	loop.emptyFinals++
	a.logf("[EmptyFinalResponse] attempt=%d stop_reason=%q incomplete_reason=%q truncated=%t phase=%q response_items=%d output_tokens=%d reasoning_tokens=%d diagnostics=%s\n",
		loop.emptyFinals, message.Completion.StopReason, message.Completion.IncompleteReason,
		message.Completion.OutputTruncated, message.Phase, len(message.ResponseItems),
		message.Usage.CompletionTokens, message.Usage.ReasoningTokens, message.ResponseDiagnostics)
	if loop.emptyFinals > maxEmptyFinalRecoveries {
		return endIteration("", updatedMessages, fmt.Errorf("%w after %d consecutive attempts", errEmptyFinalResponse, loop.emptyFinals))
	}
	a.writeStageProgress(fmt.Sprintf("Retrying empty final response (%d/%d)", loop.emptyFinals, maxEmptyFinalRecoveries))
	updatedMessages, err = a.appendEmptyFinalRecovery(updatedMessages, loop.continuations.recoveryPrompt(emptyFinalRecoveryPrompt))
	if err != nil {
		return endIteration("", updatedMessages, err)
	}
	return nextIteration(updatedMessages)
}

func (loop *AgentLoop) rejectOutput(ctx, explorationCtx context.Context, messages []map[string]any, answer answerCandidate, outputErr error) iterationResult {
	a, state := loop.agent, turnRun(ctx)
	state.noteFileFailure(outputErr)
	state.rejectedItem = answer.id
	if err := a.auditCandidate(state, answer.id, "rejected", answer.row); err != nil {
		return endIteration("", messages, err)
	}
	state.emit(answer.id, "message.completed", "commentary", "")
	failure := "交付文件检查未通过，任务尚未完成：" + outputErr.Error()
	messages, err := a.appendContinuation(messages, failure)
	if err != nil {
		return endIteration("", messages, err)
	}
	if reason := a.stageBoundaryReason(loop.iteration, explorationCtx); reason != "" {
		return endIteration(a.finishStageCheckpoint(ctx, messages, reason, loop.iteration))
	}
	switch {
	case loop.iteration >= loop.maxIterations:
		setTurnStop(ctx, turn.BudgetLimited, "max_iterations")
	case state.fileFailures >= a.stageConfig.RepeatedFailureLimit:
		setTurnStop(ctx, turn.BudgetLimited, "delivery_file_limit")
	default:
		a.writeProgress(failure)
		return nextIteration(messages)
	}
	return endIteration(a.finishWithText(ctx, messages, failure))
}
