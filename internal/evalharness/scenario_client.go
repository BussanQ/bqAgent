package evalharness

import (
	"context"
	"errors"
	"fmt"

	"bqagent/internal/agent"
	"bqagent/internal/tools"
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
