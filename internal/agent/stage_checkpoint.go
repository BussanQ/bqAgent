package agent

import (
	"context"
	"fmt"
	"strings"

	"bqagent/internal/turn"
)

func (a *Agent) stageBoundaryReason(iteration int, explorationCtx context.Context) string {
	if a.stageConfig.MaxIterations > 0 && iteration >= a.stageConfig.MaxIterations {
		return fmt.Sprintf("stage iteration budget reached (%d)", a.stageConfig.MaxIterations)
	}
	if explorationCtx.Err() != nil && a.stageConfig.Timeout > 0 {
		return "stage time budget reached"
	}
	return ""
}

func (a *Agent) finishStageCheckpoint(ctx context.Context, messages []map[string]any, reason string, iterations int) (string, []map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return "", messages, err
	}
	if state := turnRun(ctx); state == nil || state.outcome.Status == turn.Completed {
		setTurnStop(ctx, turn.BudgetLimited, reason)
	}
	a.writeStageProgress(fmt.Sprintf("Preparing stage summary after %d iterations", iterations))
	stopInstruction := map[string]any{
		"role":    "developer",
		"content": fmt.Sprintf("The current interactive analysis stage must stop now because %s. Based only on the work and tool results above, provide a concise checkpoint with exactly these sections: 已发现, 未完成, 建议下一步. State that the user can reply ‘继续’ to resume from this session. Do not call tools.", reason),
	}
	request, _, budgetErr := a.buildRequestMessagesWithTail(ctx, messages, nil, ChatCompletionOptions{}, []map[string]any{stopInstruction})
	if budgetErr != nil {
		return "", messages, budgetErr
	}
	if recordErr := a.recordRequestTaskContext(messages, request); recordErr != nil {
		return "", messages, recordErr
	}
	// The stop instruction applies only to this checkpoint request.
	messages = request[:len(request)-1]
	if err := ctx.Err(); err != nil {
		return "", messages, err
	}
	message, summaryErr := (Provider{agent: a}).invoke(ctx, "checkpoint", a.model, modelRequest{messages: request}, nil)
	if err := ctx.Err(); err != nil {
		return "", messages, err
	}
	summary := strings.TrimSpace(message.FinalContent())
	if summaryErr != nil || summary == "" {
		if err := ctx.Err(); err != nil {
			return "", messages, err
		}
		summary = fmt.Sprintf("阶段已暂停（%s）。\n\n已发现\n- 已完成 %d 轮探索，相关工具结果已保留在当前会话中。\n\n未完成\n- 仍需基于现有结果继续分析。\n\n建议下一步\n- 回复“继续”，我会沿用当前 session 和已保存的上下文继续。", reason, iterations)
	}
	if err := ctx.Err(); err != nil {
		return "", messages, err
	}
	reply, messages, err := a.finishWithText(ctx, messages, summary)
	if err != nil {
		return "", messages, err
	}
	a.writeStageProgress("Stage summary completed; waiting for confirmation to continue")
	return reply, messages, nil
}
