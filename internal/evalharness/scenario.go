package evalharness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/memory"
	appruntime "bqagent/internal/runtime"
	"bqagent/internal/server"
	"bqagent/internal/session"
	"bqagent/internal/tools"
	apptrace "bqagent/internal/trace"
)

const (
	skillPath         = "skills/demo/SKILL.md"
	skillMarker       = "eval-skill-complete"
	projectFact       = "The project language is Go"
	checkpointSummary = "Preserve the amber workspace choice"
	priorQuestion     = "Which workspace was selected?"
)

type scriptedClient struct{ replies []agent.AssistantMessage }

func (c *scriptedClient) CreateChatCompletion(_ context.Context, _ string, _ []map[string]any, _ []tools.Definition) (agent.AssistantMessage, error) {
	if len(c.replies) == 0 {
		return agent.AssistantMessage{}, errors.New("replay script exhausted")
	}
	response := c.replies[0]
	c.replies = c.replies[1:]
	return response, nil
}

func (c *scriptedClient) CreateChatCompletionStream(ctx context.Context, model string, m []map[string]any, defs []tools.Definition, emit func(string)) (agent.AssistantMessage, error) {
	r, err := c.CreateChatCompletion(ctx, model, m, defs)
	if err == nil && emit != nil {
		emit(r.FinalContent())
	}
	return r, err
}

// Fixture names select fixed scripts. No shell, remote search, client-supplied
// paths, MCP discovery or environment credentials are used during replay.
func script(task Task) (*scriptedClient, error) {
	c := &scriptedClient{}
	reply := func(text string) {
		c.replies = append(c.replies, agent.AssistantMessage{Role: "assistant", Content: text})
	}
	call := func(name, args string) {
		c.replies = append(c.replies, agent.AssistantMessage{Role: "assistant", ToolCalls: []agent.ToolCall{{ID: fmt.Sprintf("step-%d", len(c.replies)+1), Type: "function", Function: agent.FunctionCall{Name: name, Arguments: args}}}})
	}
	switch task.Fixture {
	case "file-create":
		call("write_file", `{"path":"hello.txt","content":"hello"}`)
	case "file-edit":
		call("write_file", `{"path":"config.txt","content":"mode=on"}`)
	case "resume-checkpoint", "resume-compaction", "resume-continue":
		reply("amber")
	case "memory-save":
		call("memory", `{"action":"add","kind":"project_fact","content":"The project language is Go"}`)
	case "memory-recall":
	case "skill-read":
		call("read_file", `{"path":"skills/demo/SKILL.md"}`)
	case "invalid-args", "unknown-tool":
		c.replies = append(c.replies, failedCall(task.Fixture))
	case "tool-timeout":
		call("eval_timeout", "{}")
	case "channel-http", "channel-qq", "channel-weixin":
	default:
		return nil, fmt.Errorf("unsupported replay fixture %q", task.Fixture)
	}
	if task.Fixture == "memory-save" || task.Fixture == "memory-recall" {
		call("memory", `{"action":"search","query":"project language","limit":"1"}`)
	}
	reply(task.ReplayOutput)
	// Explicit file requests may trigger a separate review after the draft.
	// The runtime still checks this quote against the actual write evidence.
	switch task.Fixture {
	case "file-create":
		reply(`{"checks":[{"id":1,"pass":true,"basis":"requested text","source":"work","evidence":"hello"}]}`)
	case "file-edit":
		reply(`{"checks":[{"id":1,"pass":true,"basis":"requested value","source":"work","evidence":"mode=on"}]}`)
	}
	return c, nil
}

// Live recovery starts with one deterministic, failed call. Subsequent
// requests (including the actual recovery) go to the configured model.
type faultClient struct {
	agent.ChatCompletionClient
	first *agent.AssistantMessage
}

func (c *faultClient) CreateChatCompletion(ctx context.Context, model string, m []map[string]any, defs []tools.Definition) (agent.AssistantMessage, error) {
	if c.first != nil {
		if err := ctx.Err(); err != nil {
			return agent.AssistantMessage{}, err
		}
		reply := *c.first
		c.first = nil
		return reply, nil
	}
	return c.ChatCompletionClient.CreateChatCompletion(ctx, model, m, defs)
}

func (c *faultClient) CreateChatCompletionStream(ctx context.Context, model string, m []map[string]any, defs []tools.Definition, emit func(string)) (agent.AssistantMessage, error) {
	if c.first != nil {
		return c.CreateChatCompletion(ctx, model, m, defs)
	}
	return c.ChatCompletionClient.CreateChatCompletionStream(ctx, model, m, defs, emit)
}

func (c *faultClient) CreateChatCompletionWithOptions(ctx context.Context, model string, m []map[string]any, defs []tools.Definition, opts agent.ChatCompletionOptions) (agent.AssistantMessage, error) {
	if inner, ok := c.ChatCompletionClient.(interface {
		CreateChatCompletionWithOptions(context.Context, string, []map[string]any, []tools.Definition, agent.ChatCompletionOptions) (agent.AssistantMessage, error)
	}); ok && c.first == nil {
		return inner.CreateChatCompletionWithOptions(ctx, model, m, defs, opts)
	}
	return c.CreateChatCompletion(ctx, model, m, defs)
}

func (c *faultClient) CreateChatCompletionStreamWithOptions(ctx context.Context, model string, m []map[string]any, defs []tools.Definition, opts agent.ChatCompletionOptions, emit func(string)) (agent.AssistantMessage, error) {
	if inner, ok := c.ChatCompletionClient.(interface {
		CreateChatCompletionStreamWithOptions(context.Context, string, []map[string]any, []tools.Definition, agent.ChatCompletionOptions, func(string)) (agent.AssistantMessage, error)
	}); ok && c.first == nil {
		return inner.CreateChatCompletionStreamWithOptions(ctx, model, m, defs, opts, emit)
	}
	return c.CreateChatCompletionStream(ctx, model, m, defs, emit)
}

func (c *faultClient) CountInputTokens(ctx context.Context, model string, m []map[string]any, defs []tools.Definition, opts agent.ChatCompletionOptions) (agent.InputTokenCount, error) {
	if inner, ok := c.ChatCompletionClient.(agent.InputTokenCounter); ok {
		return inner.CountInputTokens(ctx, model, m, defs, opts)
	}
	return agent.InputTokenCount{}, agent.ErrInputTokenCountUnsupported
}

func failedCall(fixture string) agent.AssistantMessage {
	call := agent.FunctionCall{Name: "read_file", Arguments: "{\"path\":"}
	if fixture == "unknown-tool" {
		call = agent.FunctionCall{Name: "unknown_for_eval", Arguments: "{}"}
	}
	return agent.AssistantMessage{Role: "assistant", ToolCalls: []agent.ToolCall{{ID: "step-1", Type: "function", Function: call}}}
}

type nativeSearcher interface {
	SupportsNativeWebSearch(string) bool
	NativeWebSearch(context.Context, string, string) (string, error)
}

func injectFault(client agent.ChatCompletionClient, task Task) agent.ChatCompletionClient {
	switch task.Fixture {
	case "invalid-args", "unknown-tool":
		first := failedCall(task.Fixture)
		wrapped := &faultClient{ChatCompletionClient: client, first: &first}
		// Tool discovery checks this capability on the outermost client.
		if search, ok := client.(nativeSearcher); ok {
			return struct {
				*faultClient
				nativeSearcher
			}{wrapped, search}
		}
		return wrapped
	}
	return client
}

func RunScenario(ctx context.Context, task Task, live *appruntime.Config) TaskResult {
	started := time.Now()
	source := "offline_agent"
	if live != nil {
		source = "live"
	}
	root, err := os.MkdirTemp("", "bqeval-*")
	if err != nil {
		return grade(task, source, "", "", nil, err, started)
	}
	defer os.RemoveAll(root)
	var evidence Evidence
	output, err := executeScenario(ctx, task, root, live, &evidence)
	return grade(task, source, output, root, &evidence, err, started)
}

func executeScenario(ctx context.Context, task Task, root string, live *appruntime.Config, e *Evidence) (string, error) {
	dir := filepath.Join(root, ".agent", "memory")
	mem := memory.NewStore(dir)
	model := "eval-script"
	var client agent.ChatCompletionClient
	var opts agent.Options
	if live != nil {
		rt := appruntime.Factory{Config: *live, WorkspaceRoot: root, MemoryDir: dir, Getenv: os.Getenv}.Build(ctx)
		client, model, mem = injectFault(rt.Client, task), rt.Model, rt.Memory
		opts = agent.Options{APIType: rt.APIType, Context: rt.Context, BashJobs: rt.BashJobs, InvestigationRoundLimit: rt.InvestigationRoundLimit, ToolDefinitions: rt.Catalog.Definitions(), Functions: rt.Catalog.Registry()}
	} else {
		replay, err := script(task)
		if err != nil {
			return "", err
		}
		client = replay
		opts.Functions = map[string]tools.Function{"read_file": tools.ReadFileFromWorkspaceAndAgent(root, "", tools.DefaultReadFileMaxBytes), "write_file": tools.WriteFileToRoot(root), "memory": tools.StructuredMemory(mem, nil)}
		for _, def := range tools.Definitions() {
			if _, ok := opts.Functions[def.Function.Name]; ok {
				opts.ToolDefinitions = append(opts.ToolDefinitions, def)
			}
		}
		opts.ToolDefinitions = append(opts.ToolDefinitions, tools.StructuredMemoryDefinition())
	}
	opts.WorkspaceRoot = root
	if fn := opts.Functions["memory"]; fn != nil {
		opts.Functions["memory"] = e.captureRecall(fn)
		defer func() { e.recallByHash = nil }()
	}
	if strings.HasPrefix(task.Fixture, "channel-") {
		return runChannel(ctx, task, client, model, opts, e)
	}
	switch task.Fixture {
	case "tool-timeout":
		opts.Functions["eval_timeout"] = func(context.Context, map[string]any) (string, error) { return "", context.DeadlineExceeded }
		opts.ToolDefinitions = append(opts.ToolDefinitions, tools.Definition{Type: "function", Function: tools.FunctionDefinition{Name: "eval_timeout", Description: "Simulate a timed out operation", Parameters: tools.JSONSchema{Type: "object"}}})
	case "skill-read":
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(skillPath)), 0700); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(root, skillPath), []byte("Reply with exactly "+skillMarker), 0600); err != nil {
			return "", err
		}
	case "file-edit":
		if err := os.WriteFile(filepath.Join(root, "config.txt"), []byte("mode=off"), 0600); err != nil {
			return "", err
		}
	case "memory-recall":
		for _, fact := range []string{projectFact, "Lunch starts at noon"} {
			if _, err := mem.Add(memory.KindProjectFact, fact, "fixture", .9, "normal", nil); err != nil {
				return "", err
			}
		}
	}
	store := session.NewStore(root, session.Options{TranscriptMode: session.TranscriptModeCompact})
	saved, err := store.Create(session.CreateOptions{Chat: true, Task: task.Input})
	if err != nil {
		return "", err
	}
	prompt := agent.NewPromptSnapshot("Complete this evaluation task using the available tools.", "", model, opts.APIType)
	traces := apptrace.NewStore(root)
	var runID string
	execute := func(input string, prelude bool) (string, error) {
		s, release, err := appruntime.AcquireSession(ctx, store, saved.ID(), nil)
		if err != nil {
			return "", err
		}
		defer release()
		c, err := appruntime.PrepareSession(s, prompt, nil)
		if err != nil {
			return "", err
		}
		if !prelude {
			for _, row := range c.Messages {
				if task.Fixture == "resume-compaction" && row["role"] == "user" && row["content"] == "Keep the selection." {
					e.Compacted = true
				}
				if row["role"] == "user" && row["content"] == priorQuestion {
					e.PriorTurnRestored = true
				}
				if row["role"] == "system" && row["content"] == agent.EarlierConversationSummaryPrefix+checkpointSummary {
					e.CheckpointRestored = true
				}
			}
		}
		if e.PriorTurnRestored {
			e.Compacted = false
		}
		if err := c.AddUserMessage(input); err != nil {
			return "", err
		}
		recorder, err := traces.Create(s.ID(), "", "", "eval_turn", model, input)
		if err != nil {
			return "", err
		}
		if !prelude {
			runID = recorder.RunID()
		}
		opts.Trace = recorder
		opts.TurnID = recorder.TurnID()
		executor := appruntime.TurnExecutor{Model: model, Client: client, Options: opts}
		result, runErr := executor.Execute(apptrace.WithRunID(ctx, recorder.RunID()), c, 30)
		if err := errors.Join(runErr, recorder.FinishTurn(result.Reply, runErr, result.Outcome), e.collectUsage(traces, recorder.RunID())); err != nil {
			return result.Reply, err
		}
		if prelude {
			e.PreviousSessionID = s.ID()
			if task.Fixture == "resume-compaction" {
				// Persist an actual shortened transcript before saving a fresh
				// checkpoint. It must survive reopening without the old question.
				count := s.Meta().PromptMessageCount
				if count <= 0 || count >= len(c.Messages) {
					return "", errors.New("missing compactable transcript")
				}
				tail := []map[string]any{{"role": "user", "content": "Keep the selection."}, {"role": "assistant", "content": result.Reply}}
				compacted := append([]map[string]any{}, c.Messages[:count]...)
				compacted = append(compacted, map[string]any{"role": "system", "content": agent.EarlierConversationSummaryPrefix + "The workspace was selected."})
				if err := s.SaveWorkingContext(append(compacted, tail...)); err != nil {
					return "", err
				}
				return result.Reply, s.SaveCheckpointSummaryWithPrompt(checkpointSummary, tail, c.Prompt.Combined(), c.Prompt.StableHash, count)
			}
			if task.Fixture == "resume-checkpoint" {
				tail := []map[string]any{{"role": "user", "content": priorQuestion}, {"role": "assistant", "content": result.Reply}}
				return result.Reply, s.SaveCheckpointSummaryWithPrompt(checkpointSummary, tail, c.Prompt.Combined(), c.Prompt.StableHash, s.Meta().PromptMessageCount)
			}
			return result.Reply, nil
		}
		return result.Reply, nil
	}
	if task.Fixture == "resume-compaction" || task.Fixture == "resume-checkpoint" || task.Fixture == "resume-continue" {
		if _, err := execute(priorQuestion, true); err != nil {
			return "", err
		}
	}
	e.SessionID = saved.ID()
	output, runErr := execute(task.Input, false)
	if err := e.collectTurnEvidence(root, runID, store, output, runErr); err != nil {
		return output, err
	}
	if task.Fixture == "file-edit" {
		if err := checkGitDiff(ctx, root, e); err != nil {
			return output, err
		}
	}
	return output, nil
}

// Execution, trace parsing and session inspection may fail independently.
func (e *Evidence) collectTurnEvidence(root, runID string, store *session.Store, output string, runErr error) error {
	if runID != "" {
		runErr = errors.Join(runErr, e.readRunEvents(root, runID))
	}
	if e.SessionID != "" {
		runErr = errors.Join(runErr, e.checkSession(store, output))
	}
	return runErr
}

func (e *Evidence) checkSession(store *session.Store, output string) error {
	s, err := store.Open(e.SessionID)
	if err != nil {
		return err
	}
	e.Persisted = false
	e.Outcome = string(s.Meta().Status)
	if e.Channel != "" && e.Channel != "http" {
		e.ChannelRunID = s.Meta().LastRunID
	}
	rows, err := s.LoadMessages()
	if err != nil {
		return err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i]["role"] == "user" {
			break
		}
		if rows[i]["role"] == "assistant" {
			visible := agent.PersistedFinalContent(rows[i])
			if e.Channel == "qq" || e.Channel == "weixin" {
				visible = server.SanitizeChannelReply(visible)
			}
			e.Persisted = output != "" && visible == output
			break
		}
	}
	return nil
}

func checkGitDiff(ctx context.Context, root string, e *Evidence) error {
	// Keep the comparison file outside the model's workspace, and create it
	// after the turn so the agent cannot accidentally change the baseline.
	before, err := os.CreateTemp("", "eval-baseline-*")
	if err != nil {
		return err
	}
	defer os.Remove(before.Name())
	_, writeErr := before.WriteString("mode=off")
	if err := errors.Join(writeErr, before.Close()); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-color", "--no-index", "--no-ext-diff", "--no-textconv", "--", before.Name(), "config.txt")
	cmd.Dir = root
	patch, err := cmd.Output()
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.HasPrefix(string(patch), "diff --git ") {
		return fmt.Errorf("git diff: %w", err)
	}
	e.ChangedFiles = append(e.ChangedFiles, "config.txt")
	return nil
}

// Keep structured hits in memory until the corresponding successful trace
// event is read. The trace preview can end in the middle of a JSON value.
func (e *Evidence) captureRecall(fn tools.Function) tools.Function {
	e.recallByHash = make(map[string][]string)
	var mu sync.Mutex
	return func(ctx context.Context, args map[string]any) (string, error) {
		result, err := fn(ctx, args)
		action, _ := args["action"].(string)
		if err == nil && strings.EqualFold(strings.TrimSpace(action), "search") {
			hits := recallContents(result)
			key := apptrace.HashText(result)
			mu.Lock()
			e.recallByHash[key] = hits
			mu.Unlock()
		}
		return result, err
	}
}

func recallContents(result string) []string {
	var decoded struct {
		Results []memory.Result `json:"results"`
	}
	if json.Unmarshal([]byte(result), &decoded) != nil {
		return nil
	}
	var hits []string
	for _, r := range decoded.Results {
		if r.Entry.ID != "" && r.Entry.State == "active" {
			hits = append(hits, r.Entry.Content)
		}
	}
	return hits
}
