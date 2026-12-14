package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"bqagent/internal/tools"
	apptrace "bqagent/internal/trace"
)

func replayableToolCalls(toolCalls []ToolCall) []ToolCall {
	filtered := make([]ToolCall, 0, len(toolCalls))
	for _, toolCall := range toolCalls {
		if strings.TrimSpace(toolCall.ID) == "" || strings.TrimSpace(toolCall.Function.Name) == "" || strings.TrimSpace(toolCall.Function.Arguments) == "" {
			continue
		}
		var arguments map[string]any
		if err := json.Unmarshal([]byte(toolCall.Function.Arguments), &arguments); err != nil || arguments == nil {
			continue
		}
		filtered = append(filtered, toolCall)
	}
	return filtered
}

func (a *Agent) appendEmptyFinalRecovery(messages []map[string]any, prompt string) ([]map[string]any, error) {
	recoveryMessage := map[string]any{
		"role":    "user",
		"content": prompt,
	}
	updated := append(messages, recoveryMessage)
	if err := a.recordMessages(recoveryMessage); err != nil {
		return updated, err
	}
	return updated, nil
}

func (a *Agent) appendTruncatedToolRecovery(messages []map[string]any, toolCalls []ToolCall, attempt int) ([]map[string]any, error) {
	updated := messages
	for _, toolCall := range toolCalls {
		a.emitToolResult(toolCall, truncatedToolBatchError, 0, true)
		var err error
		updated, err = a.appendToolMessage(updated, toolCall.ID, truncatedToolBatchError)
		if err != nil {
			return updated, err
		}
	}
	if attempt > maxTruncatedToolRecoveries {
		return updated, nil
	}
	recoveryMessage := map[string]any{
		"role":    "user",
		"content": "The previous assistant response reached its output-token limit while forming tool calls. No tools from that batch were executed. Reissue every required tool call in one complete response with complete JSON object arguments. Do not assume any side effects occurred.",
	}
	updated = append(updated, recoveryMessage)
	if err := a.recordMessages(recoveryMessage); err != nil {
		return updated, err
	}
	return updated, nil
}

func parseArguments(raw string) (any, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("tool arguments are empty")
	}

	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		if count := concatenatedArgumentObjects(raw); count > 1 {
			return nil, fmt.Errorf("%w; arguments contain %d concatenated JSON objects. This tool call was not executed. Reissue each intended operation as a separate tool call with a unique call ID and exactly one JSON object in arguments. Do not concatenate objects or discard any intended operation", err, count)
		}
		return nil, err
	}
	return parsed, nil
}

// Count only a complete sequence of objects. Never silently accept a valid
// prefix, combine duplicate keys, or choose one command from malformed input.
func concatenatedArgumentObjects(raw string) int {
	return len(concatenatedToolArgumentObjects(raw, 0))
}

func requireStringArgument(toolName string, args map[string]any, key string) (string, error) {
	value, ok := args[key]
	if !ok {
		return "", fmt.Errorf("tool %q missing required argument %q", toolName, key)
	}

	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("tool %q argument %q must be a string", toolName, key)
	}
	return text, nil
}

func (a *Agent) toolDefinitionsForRun() []tools.Definition {
	filtered := make([]tools.Definition, 0, len(a.toolDefinitions))
	for _, definition := range a.toolDefinitions {
		if definition.Function.Name == "web_search" && a.webSearchAvailable != nil && !a.webSearchAvailable() {
			continue
		}
		filtered = append(filtered, definition)
	}
	return filtered
}

func (a *Agent) appendToolError(messages []map[string]any, toolCallID, format string, arguments ...any) ([]map[string]any, error) {
	return a.appendToolMessage(messages, toolCallID, "Error: "+fmt.Sprintf(format, arguments...))
}

// hasSpecialToolCalls reports whether the batch contains a tool that must run
// sequentially because it recurses or mutates state later calls may depend on.
func (a *Agent) hasSpecialToolCalls(toolCalls []ToolCall) bool {
	for _, toolCall := range toolCalls {
		// A possibly side-effecting shell command must not overlap other calls
		// in its batch, including after it yields to the model.
		if toolCall.Function.Name == "bash" {
			if len(toolCalls) == 1 {
				return false
			}
			var arguments struct {
				Command string `json:"command"`
			}
			if json.Unmarshal([]byte(toolCall.Function.Arguments), &arguments) != nil || classifyBash(arguments.Command) == bashMutating {
				return true
			}
			continue
		}
		if !tools.AccessFor(toolCall.Function.Name).ReadOnly {
			return true
		}
	}
	return false
}

type toolResult struct {
	content string
	images  []tools.ToolImage
}

// Bounded workers claim calls in order. Only the owner of an index writes
// its result. Cancellation leaves unscheduled calls paired in the transcript.
func (a *Agent) runReadBatch(ctx context.Context, calls []ToolCall) []toolResult {
	results := make([]toolResult, len(calls))
	var wg sync.WaitGroup
	var next atomic.Int64
	for range min(len(calls), maxParallelTools) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= len(calls) {
					return
				}
				_, results[i].content, results[i].images = a.runRegularToolCallWithImages(ctx, calls[i])
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		for i := int(next.Load()); i < len(calls); i++ {
			results[i].content = formatToolError(err, "")
			a.emitToolResult(calls[i], results[i].content, 0, true)
		}
	}
	return results
}

func (a *Agent) invalidToolArguments(call ToolCall, result string, duration time.Duration) (string, string) {
	if a.trace != nil {
		a.trace.ToolCall(call.Function.Name, nil, result, duration, fmt.Errorf("%s", result), apptrace.ToolExecution{CallStatus: "error"})
	}
	a.emitToolResult(call, result, duration, true)
	return call.ID, result
}

// runRegularToolCall parses, dispatches, and times one non-special tool call,
// returning its tool_call_id and the result content (errors are rendered as
// "Error: ..." content, matching appendToolError). It is safe to call from
// multiple goroutines; the log/progress writers are synchronized.
const maxToolEventPreviewRunes = 4 * 1024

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

func (a *Agent) runRegularToolCall(ctx context.Context, toolCall ToolCall) (string, string) {
	id, result, _ := a.runRegularToolCallWithImages(ctx, toolCall)
	return id, result
}

// runRegularToolCallWithImages is runRegularToolCall that also returns images
// the tool attached (read_file on an image file). The caller shows them to the
// model in a user message after the batch's tool results.
func (a *Agent) runRegularToolCallWithImages(ctx context.Context, toolCall ToolCall) (string, string, []tools.ToolImage) {
	ctx, images := tools.WithImageCapture(ctx)
	id, result := a.runRegularToolCallInner(ctx, toolCall)
	if strings.HasPrefix(strings.TrimSpace(result), "Error:") {
		return id, result, nil
	}
	return id, result, images.Images()
}

func (a *Agent) runRegularToolCallInner(ctx context.Context, toolCall ToolCall) (string, string) {
	if err := ctx.Err(); err != nil {
		result := formatToolError(err, "")
		a.emitToolResult(toolCall, result, 0, true)
		return toolCall.ID, result
	}
	toolStartedAt := time.Now()
	parsedArguments, err := parseArguments(toolCall.Function.Arguments)
	if err != nil {
		result := fmt.Sprintf("Error: Invalid JSON arguments for tool %q: %v", toolCall.Function.Name, err)
		return a.invalidToolArguments(toolCall, result, time.Since(toolStartedAt))
	}
	a.logf("[Tool] %s(%v)\n", toolCall.Function.Name, parsedArguments)

	arguments, ok := parsedArguments.(map[string]any)
	if !ok {
		result := fmt.Sprintf("Error: Tool arguments for %q must decode to a JSON object", toolCall.Function.Name)
		return a.invalidToolArguments(toolCall, result, time.Since(toolStartedAt))
	}
	a.emitToolEvent(ToolEvent{
		Kind: "tool_start", ID: toolCall.ID, Name: toolCall.Function.Name,
		Status: "running", Arguments: boundedToolEventArguments(arguments),
	})
	if path, _ := arguments["path"].(string); strings.TrimSpace(path) != "" {
		a.writeStageProgress(fmt.Sprintf("Running %s on %s", toolCall.Function.Name, path))
	} else {
		a.writeStageProgress(fmt.Sprintf("Running tool %s", toolCall.Function.Name))
	}

	toolResult := ""
	var toolErr error
	var bashStatus *tools.BashJobStatus
	function, ok := a.functions[toolCall.Function.Name]
	if !ok {
		toolErr = fmt.Errorf("unknown tool '%s'", toolCall.Function.Name)
		toolResult = fmt.Sprintf("Error: Unknown tool '%s'", toolCall.Function.Name)
	} else if conflict := pendingBashConflict(ctx, toolCall.Function.Name, arguments); conflict != "" {
		toolErr = fmt.Errorf("%s", conflict)
		toolResult = formatToolError(toolErr, "")
	} else {
		run := turnRun(ctx)
		var entry *execEntry
		if run != nil {
			entry = run.ledger.begin(toolCall.ID, toolCall.Function.Name, arguments)
		}
		callCtx, _ := tools.WithBashResultCapture(ctx)
		if toolErr = ctx.Err(); toolErr == nil {
			toolResult, toolErr = function(callCtx, arguments)
		}
		bashStatus = tools.BashResultFromContext(callCtx)
		if toolErr != nil {
			toolResult = formatToolError(toolErr, boundedBashJobJSON(toolResult))
		}
		if run != nil {
			succeeded := toolErr == nil && !strings.HasPrefix(strings.TrimSpace(toolResult), "Error:")
			run.observeBashResult(entry, bashStatus, succeeded)
			if succeeded {
				run.recordDeliveryObservation(toolCall.Function.Name, arguments, toolResult, bashStatus, 4*a.contextConfig.MaxInputTokens)
			}
		}
	}
	duration := time.Since(toolStartedAt)
	execution := toolExecutionState(toolErr, bashStatus)
	logToolTiming(a.logWriter, toolCall.Function.Name, duration, toolErr, execution)
	status := toolExecutionStatus(execution)
	if status == "succeeded" {
		status = "completed"
	} else if status == tools.BashJobStatusRunning {
		status = "running in background"
	}
	a.writeStageProgress(fmt.Sprintf("Tool %s %s", toolCall.Function.Name, status))
	a.emitToolResult(toolCall, toolResult, duration, toolErr != nil, execution)
	if a.trace != nil {
		a.trace.ToolCall(toolCall.Function.Name, arguments, toolResult, duration, toolErr, execution)
		if toolErr == nil && (toolCall.Function.Name == "write_file" || toolCall.Function.Name == "edit_file") {
			if path, _ := arguments["path"].(string); strings.TrimSpace(path) != "" {
				if !filepath.IsAbs(path) {
					path = filepath.Join(a.workspaceRoot, path)
				}
				a.trace.AddArtifact(path, "file")
			}
		}
	}
	return toolCall.ID, toolResult
}

const maxToolErrorOutputChars = 12 * 1024

// boundedBashJobJSON fits a long job status within the error output limit by
// trimming its output fields. Cutting the JSON text itself would drop job_id
// and the final state that history restore relies on.
func boundedBashJobJSON(text string) string {
	status, ok := bashWaitStatus(strings.TrimSpace(text))
	if !ok || len(strings.TrimSpace(text)) <= maxToolErrorOutputChars {
		return text
	}
	status.NewOutput = ""
	status.Truncated = true
	for {
		encoded, err := json.Marshal(status)
		if err != nil {
			return text
		}
		if len(encoded) <= maxToolErrorOutputChars {
			return string(encoded)
		}
		// Command and error text can exceed the budget even with empty output.
		// Bound all free-form fields; keep job identity and exit state intact.
		field := &status.Output
		for _, candidate := range []*string{&status.Command, &status.Error} {
			if len(*candidate) > len(*field) {
				field = candidate
			}
		}
		if len(*field) == 0 {
			return string(encoded)
		}
		tail := (*field)[len(*field)-len(*field)*3/4:]
		for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
			tail = tail[1:]
		}
		*field = tail
	}
}

func formatToolError(err error, output string) string {
	output = strings.TrimSpace(output)
	if output == "" {
		return fmt.Sprintf("Error: %v", err)
	}
	if len(output) > maxToolErrorOutputChars {
		output = output[len(output)-maxToolErrorOutputChars:]
		output = "... [truncated]\n" + output
	}
	return fmt.Sprintf("Error: %v\n\nOutput before failure:\n%s", err, output)
}

// appendToolImages adds one user message carrying the images read by the
// preceding tool batch. It must follow every tool result of the batch, because
// Chat Completions forbids other messages between tool_calls and their results.
func (a *Agent) appendToolImages(messages []map[string]any, images []tools.ToolImage) ([]map[string]any, error) {
	if len(images) == 0 {
		return messages, nil
	}
	parts := make([]any, 0, len(images)*2)
	for _, image := range images {
		parts = append(parts,
			map[string]any{"type": "text", "text": "Image from read_file: " + image.Path},
			map[string]any{"type": "image_url", "image_url": map[string]any{
				"url": "data:" + image.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(image.Data),
			}},
		)
	}
	message := map[string]any{"role": "user", "content": parts, ToolImagesMessageKey: true}
	messages = append(messages, message)
	return messages, a.recordMessages(message)
}

// ToolImagesMessageKey marks the user message appendToolImages adds. It is not
// user input: history views hide it, context pruning keeps it with its tool
// batch, and it is stripped before requests are sent.
const ToolImagesMessageKey = "tool_images"

// IsToolImagesMessage reports whether message carries tool-read images rather
// than user input.
func IsToolImagesMessage(message map[string]any) bool {
	marked, _ := message[ToolImagesMessageKey].(bool)
	return marked
}

// isUserInputMessage reports whether message is a real user turn.
func isUserInputMessage(message map[string]any) bool {
	role, _ := message["role"].(string)
	return role == "user" && !IsToolImagesMessage(message)
}

// writeProgress surfaces a message to the progress writer (chat/channel/webui),
// if one is configured.
func (a *Agent) appendToolMessage(messages []map[string]any, toolCallID, content string) ([]map[string]any, error) {
	toolMessage := map[string]any{
		"role":         "tool",
		"tool_call_id": toolCallID,
		"content":      content,
	}
	messages = append(messages, toolMessage)
	if err := a.recordMessages(toolMessage); err != nil {
		return messages, err
	}
	return messages, nil
}
