package runtime

import (
	"context"
	"io"
	"strings"

	"bqagent/internal/agent"
	"bqagent/internal/session"
	"bqagent/internal/taskstate"
)

// AgentRunner binds a prepared session to one model loop. The caller owns persistence.
type AgentRunner struct {
	Client          agent.ChatCompletionClient
	Model           string
	Options         agent.Options
	TaskToolEnabled bool
}

func (e AgentRunner) Execute(ctx context.Context, c *Conversation, maxIterations int) (agent.TurnResult, error) {
	if err := ctx.Err(); err != nil {
		return agent.TurnResult{}, err
	}
	e.Options.Recorder = c.Recorder()
	e.Options.Prompt = c.Prompt
	return e.bind().RunTurn(ctx, c.Messages, maxIterations)
}

// bind filters both the advertised definitions and callable functions. This
// also applies when a low-level caller supplies a session as its recorder.
func (e AgentRunner) bind() *agent.Agent {
	opts := e.Options
	if saved, ok := opts.Recorder.(*session.Session); ok && saved != nil {
		meta := saved.Meta()
		opts.ReadOnly = opts.ReadOnly || strings.EqualFold(meta.CurrentMode, "ask")
		if meta.FastMode && opts.APIType != agent.APITypeAnthropic {
			opts.ServiceTier = "priority"
		}
	}
	opts.TaskStore = nil
	if e.TaskToolEnabled && !opts.ReadOnly {
		opts.TaskStore, _ = opts.Recorder.(taskstate.Store)
	}
	opts.ToolDefinitions, opts.Functions = ToolsForMode(opts.ReadOnly, opts.ToolDefinitions, opts.Functions)
	return agent.NewWithOptions(e.Client, e.Model, opts)
}

func (runtime Runtime) NewAgent(logWriter io.Writer, systemPrompt string, recorder agent.MessageRecorder, stream bool) *agent.Agent {
	return runtime.NewAgentWithProgress(logWriter, logWriter, systemPrompt, recorder, stream)
}

func (runtime Runtime) NewAgentWithProgress(logWriter io.Writer, progressWriter io.Writer, systemPrompt string, recorder agent.MessageRecorder, stream bool) *agent.Agent {
	runner := AgentRunner{Client: runtime.Client, Model: runtime.Model, TaskToolEnabled: runtime.TaskToolEnabled, Options: agent.Options{
		EnableNativeWebSearch:   true,
		SystemPrompt:            systemPrompt,
		APIType:                 runtime.APIType,
		LogWriter:               logWriter,
		ProgressWriter:          progressWriter,
		ToolDefinitions:         runtime.Catalog.Definitions(),
		Functions:               runtime.Catalog.Registry(),
		Recorder:                recorder,
		Stream:                  stream,
		WorkspaceRoot:           runtime.WorkspaceRoot,
		Context:                 runtime.Context,
		BashJobs:                runtime.BashJobs,
		InvestigationRoundLimit: runtime.InvestigationRoundLimit,
		DeliveryReviewEnabled:   runtime.DeliveryReviewEnabled,
	}}
	return runner.bind()
}
