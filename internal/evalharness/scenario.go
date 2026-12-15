package evalharness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
		opts = agent.Options{
			APIType: rt.APIType, Context: rt.Context, BashJobs: rt.BashJobs,
			InvestigationRoundLimit: rt.InvestigationRoundLimit,
			DeliveryReviewEnabled:   rt.DeliveryReviewEnabled,
			ToolDefinitions:         rt.Catalog.Definitions(), Functions: rt.Catalog.Registry(),
		}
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
	const systemPrompt = "Complete this evaluation task using the available tools."
	prompt := agent.NewPromptSnapshot(systemPrompt, "", model, opts.APIType)
	service := server.NewConversationService(server.ServiceOptions{
		WorkspaceRoot: root, SessionOptions: &session.Options{TranscriptMode: session.TranscriptModeCompact}, Client: client, Model: model, SystemPrompt: systemPrompt,
		APIType: opts.APIType, Context: opts.Context, BashJobs: opts.BashJobs, InvestigationRoundLimit: opts.InvestigationRoundLimit,
		ToolDefinitions: opts.ToolDefinitions, Functions: opts.Functions, RunTraceEnabled: true, DefaultMaxTurns: 30,
	})
	traces := apptrace.NewStore(root)
	var runID string
	execute := func(input string, prelude bool) (string, error) {
		options := server.TurnOptions{Invocation: server.Evaluation}
		if !prelude {
			options.HistorySink = func(role, text string) {
				switch {
				case role == "user" && text == priorQuestion:
					e.PriorTurnRestored = true
					e.Compacted = false
				case role == "user" && text == "Keep the selection." && task.Fixture == "resume-compaction":
					e.Compacted = !e.PriorTurnRestored
				case role == "system" && text == agent.EarlierConversationSummaryPrefix+checkpointSummary:
					e.CheckpointRestored = true
				}
			}
		}
		result, runErr := service.HandleTurnWithOptions(ctx, server.TurnRequest{SessionID: saved.ID(), Message: input}, options)
		if !prelude {
			runID = result.RunID
		}
		if result.RunID == "" {
			return result.Reply, errors.Join(runErr, errors.New("missing evaluation trace"))
		}
		if err := errors.Join(runErr, e.collectUsage(traces, result.RunID)); err != nil {
			return result.Reply, err
		}
		if prelude {
			e.PreviousSessionID = result.SessionID
			if task.Fixture == "resume-continue" {
				return result.Reply, nil
			}
			// The shortened transcript and checkpoint are fixtures, written between settled turns.
			s, release, err := appruntime.AcquireSession(ctx, store, saved.ID(), nil)
			if err != nil {
				return "", err
			}
			defer release()
			messages, err := s.LoadWorkingMessages()
			if err != nil {
				return "", err
			}
			if task.Fixture == "resume-compaction" {
				// Persist an actual shortened transcript before saving a fresh
				// checkpoint. It must survive reopening without the old question.
				count := s.Meta().PromptMessageCount
				if count <= 0 || count >= len(messages) {
					return "", errors.New("missing compactable transcript")
				}
				tail := []map[string]any{{"role": "user", "content": "Keep the selection."}, {"role": "assistant", "content": result.Reply}}
				compacted := append([]map[string]any{}, messages[:count]...)
				compacted = append(compacted, map[string]any{"role": "system", "content": agent.EarlierConversationSummaryPrefix + "The workspace was selected."})
				if err := s.SaveWorkingContext(append(compacted, tail...)); err != nil {
					return "", err
				}
				return result.Reply, s.SaveCheckpointSummaryWithPrompt(checkpointSummary, tail, prompt.Combined(), prompt.StableHash, count)
			}
			if task.Fixture == "resume-checkpoint" {
				tail := []map[string]any{{"role": "user", "content": priorQuestion}, {"role": "assistant", "content": result.Reply}}
				return result.Reply, s.SaveCheckpointSummaryWithPrompt(checkpointSummary, tail, prompt.Combined(), prompt.StableHash, s.Meta().PromptMessageCount)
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
