package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"bqagent/internal/agent"
	appserver "bqagent/internal/server"
	"bqagent/internal/workspace"
)

func runForeground(ctx context.Context, stdout, stderr io.Writer, getenv func(string) string, ws *workspace.Workspace, systemPrompt, task string, options cliOptions) int {
	herdrReporter := newHerdrReporter(getenv, options)
	defer herdrReporter.Close()
	herdrReporter.Report("working", effectiveSessionID(options))
	if effectiveSessionID(options) != "" && strings.TrimSpace(task) == "" {
		fmt.Fprintln(stderr, "resume requires a follow-up task")
		return 1
	}

	if ctx.Err() != nil {
		return 1
	}
	var startup bytes.Buffer
	status := stderr
	if !options.sessionRun {
		status = io.MultiWriter(stderr, &startup)
	}
	service, broker := buildConversationService(ctx, getenv, ws, systemPrompt, status, false)
	defer broker.Close()
	invocation := appserver.Foreground
	if options.sessionRun {
		invocation = appserver.Background
	}
	var usage agent.LiveTokenUsage
	ctx = agent.WithLiveTokenUsage(ctx, func(u agent.LiveTokenUsage) { usage = u })
	_, err := service.HandleTurnWithOptions(ctx, appserver.TurnRequest{SessionID: effectiveSessionID(options), Message: task}, appserver.TurnOptions{
		Invocation:       invocation,
		Stream:           true,
		TokenSink:        io.Discard,
		OutputWriter:     stdout,
		ProgressWriter:   stdout,
		ErrorWriter:      stderr,
		SessionLogHeader: startup.String(),
		SessionSink:      func(id string) { herdrReporter.Report("working", id) },
		RenderUsage:      func(w io.Writer) { writeTurnTokenUsage(w, usage) },
	})
	if err != nil {
		return 1
	}
	return 0
}
