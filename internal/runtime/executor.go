package runtime

import (
	"context"
	"errors"
	"strings"

	"bqagent/internal/agent"
	"bqagent/internal/session"
	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

const askModeSystemPrompt = `# Ask mode

The current conversation is in Ask mode. Provide read-only question answering and analysis only.
You may inspect workspace files and retrieve information with the available read-only tools. Do not modify, create, rename, or delete files; do not execute shell commands; do not install anything; do not change memory; and do not start or control external coding agents or subagents.
If the user asks you to make a change or execute a command, explain that Ask mode is read-only and ask them to switch to Run mode with /run before repeating the request.`

func PromptForMode(prompt agent.PromptSnapshot, readOnly bool) agent.PromptSnapshot {
	if !readOnly {
		return prompt
	}
	stable := strings.TrimSpace(prompt.Stable)
	if stable != "" {
		stable += "\n\n"
	}
	stable += askModeSystemPrompt
	return agent.NewFrozenPromptSnapshot(stable, prompt.SessionContext)
}

func ToolsForMode(readOnly bool, definitions []tools.Definition, functions map[string]tools.Function) ([]tools.Definition, map[string]tools.Function) {
	if !readOnly {
		return definitions, functions
	}
	filteredDefinitions := make([]tools.Definition, 0, len(definitions))
	for _, definition := range definitions {
		if tools.AccessFor(definition.Function.Name).ReadOnly {
			filteredDefinitions = append(filteredDefinitions, definition)
		}
	}
	filteredFunctions := make(map[string]tools.Function, len(definitions))
	for name, function := range functions {
		if tools.AccessFor(name).ReadOnly {
			filteredFunctions[name] = function
		}
	}
	return filteredDefinitions, filteredFunctions
}

type SessionQueue interface {
	LockContext(context.Context, string) (func(), error)
}

// CreateSession acquires the first lease and rolls back an abandoned creation.
func CreateSession(ctx context.Context, store *session.Store, options session.CreateOptions, queue SessionQueue) (*session.Session, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	fresh, err := store.Create(options)
	if err != nil {
		return nil, nil, err
	}
	saved, release, err := AcquireSession(ctx, store, fresh.ID(), queue)
	if err != nil && ctx.Err() != nil {
		if cleanupErr := fresh.DiscardUnstarted(); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}
	return saved, release, err
}

// AcquireSession orders the optional in-process queue before the OS writer
// lease. Acquire the lease before looking at mutable metadata or snapshots.
func AcquireSession(ctx context.Context, store *session.Store, id string, queue SessionQueue) (*session.Session, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	id, err := session.CanonicalID(id)
	if err != nil {
		return nil, nil, err
	}
	unlock := func() {}
	if queue != nil {
		unlock, err = queue.LockContext(ctx, id)
		if err != nil {
			return nil, nil, err
		}
	}
	saved, release, err := store.OpenForWrite(id)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	closeLease := func() { release(); unlock() }
	if err := ctx.Err(); err != nil {
		closeLease()
		return nil, nil, err
	}
	return saved, closeLease, nil
}

// TurnExecutor binds per-session capabilities and owns built-in turn settlement.
// Callers retain their respective transports, event sinks and trace lifetime.
type TurnExecutor struct {
	Client          agent.ChatCompletionClient
	Model           string
	Options         agent.Options
	TaskToolEnabled bool
}

func (e TurnExecutor) Execute(ctx context.Context, c *Conversation, maxIterations int) (agent.TurnResult, error) {
	opts := e.Options
	opts.Recorder = c.Recorder()
	opts.Prompt = c.Prompt
	opts.TaskStore = nil
	if c.Session != nil {
		opts.ReadOnly = opts.ReadOnly || strings.EqualFold(c.Session.Meta().CurrentMode, "ask")
		if e.TaskToolEnabled && !opts.ReadOnly {
			opts.TaskStore = c.Session
		}
		if c.Session.Meta().FastMode && opts.APIType != agent.APITypeAnthropic {
			opts.ServiceTier = "priority"
		}
	}
	opts.ToolDefinitions, opts.Functions = ToolsForMode(opts.ReadOnly, opts.ToolDefinitions, opts.Functions)
	app := agent.NewWithOptions(e.Client, e.Model, opts)
	result, err := app.RunTurn(ctx, c.Messages, maxIterations)
	err = c.FinishTurn(&result, err)
	return result, err
}

// FinishTurn keeps the exact managed history even on failure. A second round
// of pruning here can lose investigation results or revive a stale summary.
func (c *Conversation) FinishTurn(result *agent.TurnResult, runErr error) error {
	if len(result.Messages) > 0 {
		c.Messages = result.Messages
		if err := c.SaveWorkingContext(); err != nil {
			runErr = errors.Join(runErr, err)
		}
	}
	if runErr != nil {
		status := turn.Failed
		if errors.Is(runErr, context.Canceled) {
			status = turn.Interrupted
		}
		result.Outcome.Set(status, runErr.Error())
	} else if result.Outcome.Status == "" {
		result.Outcome.Status = turn.Completed
	}
	if c.Session != nil {
		if err := c.Session.MarkTurnEnded(result.Outcome); err != nil {
			runErr = errors.Join(runErr, err)
			result.Outcome.Set(turn.Failed, runErr.Error())
		}
	}
	return runErr
}
