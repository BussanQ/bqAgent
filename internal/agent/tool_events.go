package agent

import (
	"strings"
	"time"

	"bqagent/internal/tools"
	apptrace "bqagent/internal/trace"
)

func (a *Agent) emitToolEvent(event ToolEvent) {
	if a == nil || a.toolEventSink == nil {
		return
	}
	event.Seq = a.toolEventSeq.Add(1)
	a.toolEventSink.EmitToolEvent(event)
}

func (a *Agent) emitToolResult(toolCall ToolCall, result string, duration time.Duration, failed bool, execution ...apptrace.ToolExecution) {
	preview, truncated := boundedToolEventPreview(result)
	state := apptrace.ToolExecution{CallStatus: "success"}
	if failed {
		state.CallStatus = "error"
	}
	if len(execution) > 0 {
		state = execution[0]
	}
	a.emitToolEvent(ToolEvent{
		ToolExecution: state,
		Kind:          "tool_result", ID: toolCall.ID, Name: toolCall.Function.Name,
		Status: toolExecutionStatus(state), Preview: preview, DurationMS: duration.Milliseconds(), Truncated: truncated,
	})
}

func toolExecutionStatus(state apptrace.ToolExecution) string {
	if state.ExecutionStatus != "" {
		if state.ExecutionStatus == tools.BashJobStatusCompleted {
			return "succeeded"
		}
		return state.ExecutionStatus
	}
	if state.CallStatus == "error" {
		return "failed"
	}
	return "succeeded"
}

func toolExecutionState(err error, job *tools.BashJobStatus) apptrace.ToolExecution {
	state := apptrace.ToolExecution{CallStatus: "success"}
	if err != nil {
		state.CallStatus = "error"
	}
	if job != nil {
		delivered := job.Status != tools.BashJobStatusRunning
		state.ExecutionStatus = job.Status
		state.JobID = job.JobID
		state.ExitCode = job.ExitCode
		state.ResultDelivered = &delivered
	}
	return state
}

func boundedToolEventPreview(value string) (string, bool) {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) <= maxToolEventPreviewRunes {
		return string(runes), false
	}
	return string(runes[:maxToolEventPreviewRunes]) + "\n... [preview truncated]", true
}

func boundedToolEventArguments(arguments map[string]any) map[string]any {
	redacted := apptrace.RedactMap(arguments)
	bounded, _ := boundToolEventValue(redacted, 0).(map[string]any)
	return bounded
}

func boundToolEventValue(value any, depth int) any {
	if depth >= 5 {
		return "[depth limit]"
	}
	switch typed := value.(type) {
	case map[string]any:
		result := make(map[string]any)
		count := 0
		for key, item := range typed {
			if count >= 64 {
				result["..."] = "[entry limit]"
				break
			}
			result[key] = boundToolEventValue(item, depth+1)
			count++
		}
		return result
	case []any:
		limit := len(typed)
		if limit > 32 {
			limit = 32
		}
		result := make([]any, 0, limit+1)
		for _, item := range typed[:limit] {
			result = append(result, boundToolEventValue(item, depth+1))
		}
		if len(typed) > limit {
			result = append(result, "[item limit]")
		}
		return result
	case string:
		preview, _ := boundedToolEventPreview(typed)
		if len([]rune(preview)) > 1024 {
			return string([]rune(preview)[:1024]) + "..."
		}
		return preview
	default:
		return value
	}
}
