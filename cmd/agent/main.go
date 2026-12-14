package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"bqagent/internal/logging"
	appruntime "bqagent/internal/runtime"
	"bqagent/internal/session"
	"bqagent/internal/version"
	"bqagent/internal/workspace"
)

type runDeps struct {
	getwd           func() (string, error)
	executable      func() (string, error)
	setenv          func(string, string) error
	startBackground func(executable string, args []string, dir, outputPath string) error
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Stdin, os.Stdout, os.Stderr, os.Args[1:], os.Getenv))
}

func run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args []string, getenv func(string) string) int {
	return runWithDeps(ctx, stdin, stdout, stderr, args, getenv, runDeps{
		getwd:           os.Getwd,
		executable:      os.Executable,
		setenv:          os.Setenv,
		startBackground: startBackgroundProcess,
	})
}

func runWithDeps(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args []string, getenv func(string) string, deps runDeps) int {
	options, taskArgs, err := parseCLIWithHelp(args, stdout)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		for _, arg := range args {
			if strings.HasPrefix(arg, "--doctor") || strings.HasPrefix(arg, "-doctor") {
				return 2
			}
		}
		return 1
	}
	if options.version {
		fmt.Fprintln(stdout, "bqagent", version.String())
		return 0
	}
	if options.acp {
		return runACP(ctx, stdin, stdout, stderr, getenv)
	}
	task := strings.Join(taskArgs, " ")
	if options.usesTUI(task) && !interactiveTerminal(stdin, stdout, getenv) {
		fmt.Fprintln(stderr, tuiTerminalRequired)
		return 1
	}
	if options.sessionRun && strings.TrimSpace(task) == "" {
		fmt.Fprintln(stderr, "session runner requires a task")
		return 1
	}
	if options.sessionRun || options.serverRun {
		stdout = logging.NewTimestampWriter(stdout)
		stderr = logging.NewTimestampWriter(stderr)
	}

	if options.ilinkLogin {
		return runIlinkLogin(ctx, stdout, stderr, options)
	}
	if options.ilinkStatus {
		return runIlinkStatus(ctx, stdout, stderr, options)
	}

	cwd, err := deps.getwd()
	if err != nil {
		fmt.Fprintln(stderr, err)
		if options.doctor {
			return 2
		}
		return 1
	}

	ws, err := workspace.Discover(cwd)
	if err != nil {
		fmt.Fprintln(stderr, err)
		if options.doctor {
			return 2
		}
		return 1
	}
	// Resolve the global config from the injected process environment as well,
	// so embedded/test callers do not accidentally read or mutate the host user's
	// real ~/.agent when they provide an isolated environment.
	if agentDir := globalAgentDirFromEnv(getenv); agentDir != "" {
		ws.GlobalAgentDir = agentDir
	} else {
		ws.GlobalAgentDir = ""
	}
	if options.compactSession != "" || options.restoreFullSession != "" {
		if err := ctx.Err(); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		store := session.NewStore(ws.Root, session.Options{AgentDir: ws.AgentDir()})
		if options.compactSession != "" {
			var backup string
			backup, err = store.CompactSession(options.compactSession)
			if backup != "" {
				fmt.Fprintln(stdout, "已校验会话备份", backup)
			}
		} else {
			err = store.RestoreFullSession(options.restoreFullSession)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, "会话存储模式已更新")
		return 0
	}
	if err := options.resolveResume(ws); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	dotEnv := loadWorkspaceDotEnv(getenv, ws.Root, options.subagentRun != "")
	if options.doctor {
		return runDoctor(ctx, stdout, stderr, options, ws, appruntime.MergeEnv(getenv, dotEnv))
	}
	if err := applyDotEnv(getenv, deps.setenv, dotEnv); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	getenv = appruntime.MergeEnv(getenv, dotEnv)

	if err := ws.EnsureDefaults(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if options.subagentRun != "" {
		return runSubagentWorker(ctx, stderr, getenv, ws, options.subagentRun, options.subagentLease)
	}

	systemPrompt, err := ws.BuildSystemPrompt("")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	if options.background {
		if options.server {
			return runServerInBackground(stdout, stderr, deps, ws, options)
		}
		return runInBackground(stdout, stderr, deps, ws, options, taskArgs, getenv)
	}

	if options.server || options.serverRun {
		return runServer(ctx, stdout, stderr, getenv, ws, systemPrompt, options)
	}

	if options.usesTUI(task) {
		return runTUI(ctx, stdin, stdout, stderr, getenv, ws, systemPrompt, options)
	}

	return runForeground(ctx, stdout, stderr, getenv, ws, systemPrompt, task, options)
}
