package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"bqagent/internal/turn"
)

// DeliveryReview keeps the draft private while validating the delivery and
// resolving input that may have arrived during verification.
type DeliveryReview struct {
	tail        []map[string]any
	emptyFinals int
}

type answerCandidate struct {
	message      AssistantMessage
	row          map[string]any
	id           string
	pending      bool
	continuation string
}

func (review *DeliveryReview) consider(ctx, explorationCtx context.Context, loop *AgentLoop, updatedMessages []map[string]any, answer answerCandidate) iterationResult {
	a, state, inputs := loop.agent, turnRun(ctx), loop.inputs
	message, requestMessage, itemID, candidate, continuation := answer.message, answer.row, answer.id, answer.pending, answer.continuation
	canContinue := loop.iteration < loop.maxIterations && a.stageBoundaryReason(loop.iteration, explorationCtx) == ""
	var err, reviewErr error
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
			review.emptyFinals = 0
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
		if state.canAcceptFollowUp() && (!a.readOnly || len(deliveryOutputs(state.deliveryInputs())) == 0) {
			var decision *iterationResult
			decision, reviewErr = review.verify(ctx, explorationCtx, loop, updatedMessages, answer, finalContent)
			if decision != nil {
				return *decision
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
			if err := a.recordFinal(state, itemID, "", requestMessage); err != nil {
				return endIteration("", updatedMessages, err)
			}
			updatedMessages = append(updatedMessages, requestMessage)
		}
		if state != nil {
			state.finalItem = itemID
			if reviewErr != nil {
				if errors.Is(reviewErr, errOutputCheckLimit) {
					state.outcome.Reason = "output_check_limit"
					state.outcome.Notice = "交付文件超出格式检查上限，未验证文件格式（" + reviewErr.Error() + "）。"
				} else {
					state.outcome.Reason = "delivery_review_unavailable"
					state.outcome.Notice = "自动交付复核未完成（" + reviewErr.Error() + "），结果未经复核。"
				}
				a.writeProgress(state.outcome.Notice)
			}
		}
		return endIteration(finalContent, updatedMessages, nil)
	}

	state.emit(itemID, "message.completed", "commentary", "")
	review.emptyFinals++
	a.logf("[EmptyFinalResponse] attempt=%d stop_reason=%q incomplete_reason=%q truncated=%t phase=%q response_items=%d output_tokens=%d reasoning_tokens=%d diagnostics=%s\n",
		review.emptyFinals, message.Completion.StopReason, message.Completion.IncompleteReason,
		message.Completion.OutputTruncated, message.Phase, len(message.ResponseItems),
		message.Usage.CompletionTokens, message.Usage.ReasoningTokens, message.ResponseDiagnostics)
	if review.emptyFinals > maxEmptyFinalRecoveries {
		return endIteration("", updatedMessages, fmt.Errorf("%w after %d consecutive attempts", errEmptyFinalResponse, review.emptyFinals))
	}
	a.writeStageProgress(fmt.Sprintf("Retrying empty final response (%d/%d)", review.emptyFinals, maxEmptyFinalRecoveries))
	updatedMessages, err = a.appendEmptyFinalRecovery(updatedMessages, loop.continuations.recoveryPrompt(emptyFinalRecoveryPrompt))
	if err != nil {
		return endIteration("", updatedMessages, err)
	}
	return nextIteration(updatedMessages)
}

func (review *DeliveryReview) verify(ctx, explorationCtx context.Context, loop *AgentLoop, updatedMessages []map[string]any, answer answerCandidate, finalContent string) (*iterationResult, error) {
	a, state := loop.agent, turnRun(ctx)
	requestMessage, itemID := answer.row, answer.id
	var err, reviewErr error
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
		decision := endIteration("", updatedMessages, errors.Join(err, a.auditCandidate(state, itemID, "interrupted", requestMessage)))
		return &decision, nil
	}
	if explorationCtx.Err() != nil {
		if err := a.auditCandidate(state, itemID, "interrupted", requestMessage); err != nil {
			decision := endIteration("", updatedMessages, err)
			return &decision, nil
		}
		state.emit(itemID, "message.completed", "commentary", "")
		decision := endIteration(a.finishStageCheckpoint(ctx, updatedMessages, a.stageBoundaryReason(loop.iteration, explorationCtx), loop.iteration))
		return &decision, nil
	}
	if fileFailure != "" || reviewFeedback != "" {
		state.rejectedItem = itemID
		if err := a.auditCandidate(state, itemID, "rejected", requestMessage); err != nil {
			decision := endIteration("", updatedMessages, err)
			return &decision, nil
		}
		state.emit(itemID, "message.completed", "commentary", "")
		stopReply, progress := fileFailure, fileFailure
		if reviewFeedback != "" {
			review.tail = []map[string]any{requestMessage, {"role": "developer", "content": reviewFeedback}}
			stopReply = "已达到本轮执行上限，部分任务要求尚未确认完成。"
			progress = "正在补充核验交付结果…"
		} else {
			updatedMessages, err = a.appendContinuation(updatedMessages, fileFailure)
			if err != nil {
				decision := endIteration("", updatedMessages, err)
				return &decision, nil
			}
		}

		if reason := a.stageBoundaryReason(loop.iteration, explorationCtx); reason != "" {
			decision := endIteration(a.finishStageCheckpoint(ctx, updatedMessages, reason, loop.iteration))
			return &decision, nil
		}
		limitReason := ""
		switch {
		case loop.iteration >= loop.maxIterations:
			limitReason = "max_iterations"
		case state.fileFailures >= a.stageConfig.RepeatedFailureLimit:
			limitReason = "delivery_file_limit"
		case state.reviewFailures >= a.stageConfig.RepeatedFailureLimit:
			limitReason = "delivery_review_limit"
		}
		if limitReason != "" {
			setTurnStop(ctx, turn.BudgetLimited, limitReason)
			decision := endIteration(a.finishWithText(ctx, updatedMessages, stopReply))
			return &decision, nil
		}
		a.writeProgress(progress)
		decision := nextIteration(updatedMessages)
		return &decision, nil
	}

	return nil, reviewErr
}
