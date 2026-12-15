package agent

import (
	"context"
	"encoding/json"
	"errors"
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
	err     error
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
				results[i] = a.runRegularToolCallWithImages(ctx, calls[i])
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

func (a *Agent) invalidToolArguments(call ToolCall, result string, duration time.Duration) (string, error) {
	err := errors.New(result)
	if a.trace != nil {
		a.trace.ToolCall(call.Function.Name, nil, result, duration, err, apptrace.ToolExecution{CallStatus: "error"})
	}
	a.emitToolResult(call, result, duration, true)
	return result, err
}

// runRegularToolCall parses, dispatches, and times one non-special tool call,
// returning its tool_call_id and the result content (errors are rendered as
// "Error: ..." content, matching appendToolError). It is safe to call from
// multiple goroutines; the log/progress writers are synchronized.
const maxToolEventPreviewRunes = 4 * 1024

func (a *Agent) runRegularToolCall(ctx context.Context, toolCall ToolCall) (string, string) {
	return toolCall.ID, a.runRegularToolCallWithImages(ctx, toolCall).content
}

// runRegularToolCallWithImages is runRegularToolCall that also returns images
// the tool attached (read_file on an image file). The caller shows them to the
// model in a user message after the batch's tool results.
func (a *Agent) runRegularToolCallWithImages(ctx context.Context, toolCall ToolCall) toolResult {
	ctx, images := tools.WithImageCapture(ctx)
	result, err := a.runRegularToolCallInner(ctx, toolCall)
	if strings.HasPrefix(strings.TrimSpace(result), "Error:") {
		return toolResult{content: result, err: err}
	}
	return toolResult{content: result, images: images.Images(), err: err}
}

func (a *Agent) runRegularToolCallInner(ctx context.Context, toolCall ToolCall) (string, error) {
	if err := ctx.Err(); err != nil {
		result := formatToolError(err, "")
		a.emitToolResult(toolCall, result, 0, true)
		return result, err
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
			if succeeded && a.deliveryReviewEnabled {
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
	return toolResult, toolErr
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
