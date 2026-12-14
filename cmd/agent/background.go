package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"bqagent/internal/extagent"
	"bqagent/internal/session"
	"bqagent/internal/subagent"
	"bqagent/internal/workspace"
)

func runSubagentWorker(ctx context.Context, stderr io.Writer, getenv func(string) string, ws *workspace.Workspace, id, lease string) int {
	runtimeConfig := runtimeConfigFromSources(getenv, ws.AgentDir())
	externalConfig := extagent.ConfigFromEnv(getenv, ws.Root)
	broker := extagent.NewDetectingBroker(ctx, extagent.NewStateStore(ws.Root, session.Options{AgentDir: ws.AgentDir()}), externalConfig, nil, nil)
	defer broker.Close()
	manager := subagent.NewWorkerManager(ws.Root, broker, runtimeConfig.RunTraceEnabled)
	if err := manager.RunPersisted(ctx, id, lease); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func runInBackground(stdout, stderr io.Writer, deps runDeps, ws *workspace.Workspace, options cliOptions, taskArgs []string, getenv func(string) string) int {
	task := strings.Join(taskArgs, " ")
	if strings.TrimSpace(task) == "" {
		fmt.Fprintln(stderr, "background mode requires a task")
		return 1
	}

	sessionOptions := session.DefaultOptions()
	sessionOptions.TranscriptMode = session.NormalizeTranscriptMode(getenv("SESSION_TRANSCRIPT_MODE"))
	sessionOptions.AgentDir = ws.AgentDir()
	store := session.NewStore(ws.Root, sessionOptions)
	sessionID := effectiveSessionID(options)
	var (
		savedSession *session.Session
		err          error
	)
	if sessionID == "" {
		savedSession, err = store.Create(session.CreateOptions{Task: task, Background: true})
	} else {
		savedSession, err = store.Open(sessionID)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	markLaunchFailed := func(cause error) error {
		// A failed resume never acquired the right to alter the previous turn.
		if sessionID != "" {
			return nil
		}
		saved, release, err := store.OpenForWrite(savedSession.ID())
		if err != nil {
			return err
		}
		defer release()
		return saved.MarkFailed(cause)
	}
	executable, err := deps.executable()
	if err != nil {
		if markErr := markLaunchFailed(err); markErr != nil {
			fmt.Fprintf(stderr, "mark session failed: %v\n", markErr)
		}
		fmt.Fprintln(stderr, err)
		return 1
	}

	childArgs := []string{"--session-run", "--session-id", savedSession.ID()}
	childArgs = append(childArgs, taskArgs...)

	if err := deps.startBackground(executable, childArgs, ws.Root, savedSession.OutputPath()); err != nil {
		if markErr := markLaunchFailed(err); markErr != nil {
			fmt.Fprintf(stderr, "mark session failed: %v\n", markErr)
		}
		fmt.Fprintln(stderr, err)
		return 1
	}

	fmt.Fprintf(stdout, "session_id: %s\nsession_dir: %s\noutput_log: %s\n", savedSession.ID(), savedSession.Dir(), savedSession.OutputPath())
	return 0
}

func startBackgroundProcess(executable string, args []string, dir, outputPath string) error {
	logFile, err := os.OpenFile(outputPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer logFile.Close()

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer devNull.Close()

	command := exec.Command(executable, args...)
	command.Dir = dir
	command.Stdout = logFile
	command.Stderr = logFile
	command.Stdin = devNull
	if err := command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}
