package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"bqagent/internal/agent"
	"bqagent/internal/extagent"
	"bqagent/internal/logging"
	appruntime "bqagent/internal/runtime"
	"bqagent/internal/session"
	"bqagent/internal/subagent"
	apptrace "bqagent/internal/trace"
	"bqagent/internal/turn"
	"bqagent/internal/version"
	"bqagent/internal/workspace"
)

type cliOptions struct {
	version         bool
	acp             bool
	doctor          bool
	doctorActive    bool
	doctorJSON      bool
	background      bool
	server          bool
	ilinkLogin      bool
	ilinkStatus     bool
	listen          string
	serverURL       string
	resumeID        string
	resumeRequested bool
	sessionID       string
	sessionRun      bool
	serverRun       bool
	subagentRun     string
	subagentLease   string
}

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
		return runInBackground(stdout, stderr, deps, ws, options, taskArgs)
	}

	if options.server || options.serverRun {
		return runServer(ctx, stdout, stderr, getenv, ws, systemPrompt, options)
	}

	if options.usesTUI(task) {
		return runTUI(ctx, stdin, stdout, stderr, getenv, ws, systemPrompt, options)
	}

	return runForeground(ctx, stdout, stderr, getenv, ws, systemPrompt, task, options)
}

func globalAgentDirFromEnv(getenv func(string) string) string {
	if getenv == nil {
		return ""
	}
	home := strings.TrimSpace(getenv("HOME"))
	if home == "" {
		home = strings.TrimSpace(getenv("USERPROFILE"))
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".agent")
}

func loadWorkspaceDotEnv(getenv func(string) string, root string, subagentWorker bool) map[string]string {
	if subagentWorker && getenv != nil && envEnabledStrict(getenv("BQAGENT_SKIP_WORKSPACE_DOTENV")) {
		return map[string]string{}
	}
	return appruntime.LoadDotEnv(root)
}

func applyDotEnv(getenv func(string) string, setenv func(string, string) error, values map[string]string) error {
	if setenv == nil {
		return nil
	}
	for key, value := range values {
		if getenv != nil && getenv(key) != "" {
			continue
		}
		if err := setenv(key, value); err != nil {
			return fmt.Errorf("set environment variable %s: %w", key, err)
		}
	}
	return nil
}

func parseCLI(args []string) (cliOptions, []string, error) {
	return parseCLIWithHelp(args, io.Discard)
}

func parseCLIWithHelp(args []string, helpOutput io.Writer) (cliOptions, []string, error) {
	fs := flag.NewFlagSet("bqagent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {} // Errors are reported by runWithDeps; only help prints usage.

	var options cliOptions
	var daemon bool
	for _, name := range []string{"v", "V", "version"} {
		fs.BoolVar(&options.version, name, false, "显示构建版本并退出")
	}
	fs.BoolVar(&options.acp, "acp", false, "serve ACP over stdin/stdout for native chat clients (tools run without approval prompts)")
	fs.BoolVar(&options.doctor, "doctor", false, "inspect local readiness without starting a conversation")
	fs.BoolVar(&options.doctorActive, "doctor-active", false, "perform bounded storage, ACP and MCP probes (requires --doctor)")
	fs.BoolVar(&options.doctorJSON, "doctor-json", false, "print diagnostic JSON (requires --doctor)")
	fs.BoolVar(&options.background, "background", false, "run the task in the background")
	fs.BoolVar(&daemon, "d", false, "run the HTTP server in the background")
	fs.BoolVar(&options.server, "server", false, "run a long-lived HTTP server")
	fs.BoolVar(&options.ilinkLogin, "ilink-login", false, "trigger the running server's iLink login flow")
	fs.BoolVar(&options.ilinkStatus, "ilink-status", false, "fetch the running server's iLink login status")
	fs.StringVar(&options.listen, "listen", "127.0.0.1:8080", "HTTP listen address for server mode")
	fs.StringVar(&options.serverURL, "server-url", "http://127.0.0.1:8080", "base URL of a running server for client-style commands")
	fs.StringVar(&options.resumeID, "resume", "", "resume a session; omit the ID to resume the latest conversation in this workspace")
	fs.StringVar(&options.sessionID, "session-id", "", "internal session identifier")
	fs.BoolVar(&options.sessionRun, "session-run", false, "internal background session runner")
	fs.BoolVar(&options.serverRun, "server-run", false, "internal background server runner")
	fs.StringVar(&options.subagentRun, "subagent-run", "", "internal persisted subagent worker id")
	fs.StringVar(&options.subagentLease, "subagent-lease", "", "internal subagent execution lease")

	if err := fs.Parse(normalizeResumeArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printCLIHelp(helpOutput, fs)
		}
		return cliOptions{}, nil, err
	}
	if options.version {
		return options, fs.Args(), nil
	}
	var acpConflict string
	fs.Visit(func(option *flag.Flag) {
		if option.Name == "resume" {
			options.resumeRequested = true
		}
		if option.Name != "acp" {
			acpConflict = option.Name
		}
	})
	if options.acp && (acpConflict != "" || len(fs.Args()) > 0) {
		return cliOptions{}, nil, fmt.Errorf("--acp cannot be combined with other options or a task; sessions are controlled through ACP")
	}
	if (options.doctorActive || options.doctorJSON) && !options.doctor {
		return cliOptions{}, nil, fmt.Errorf("--doctor-active and --doctor-json require --doctor")
	}
	if options.doctor && (daemon || options.background || options.server || options.ilinkLogin || options.ilinkStatus || options.sessionRun || options.serverRun || options.resumeRequested || options.sessionID != "" || options.subagentRun != "" || options.subagentLease != "" || len(fs.Args()) > 0) {
		return cliOptions{}, nil, fmt.Errorf("--doctor cannot be combined with task execution flags")
	}
	if daemon {
		options.server = true
		options.background = true
	}
	if options.resumeRequested && options.sessionID != "" {
		return cliOptions{}, nil, fmt.Errorf("--resume and --session-id cannot be used together")
	}
	if options.background && options.sessionRun {
		return cliOptions{}, nil, fmt.Errorf("--background cannot be combined with --session-run")
	}
	if options.background && options.serverRun {
		return cliOptions{}, nil, fmt.Errorf("--background cannot be combined with --server-run")
	}
	if (options.server || options.serverRun) && (options.resumeRequested || effectiveSessionID(options) != "") {
		return cliOptions{}, nil, fmt.Errorf("--server cannot be combined with --resume or --session-id")
	}
	if options.ilinkLogin && options.ilinkStatus {
		return cliOptions{}, nil, fmt.Errorf("--ilink-login cannot be combined with --ilink-status")
	}
	if (options.ilinkLogin || options.ilinkStatus) && (options.background || options.server || options.sessionRun || options.serverRun || options.resumeRequested || effectiveSessionID(options) != "") {
		return cliOptions{}, nil, fmt.Errorf("--ilink-login and --ilink-status cannot be combined with execution or server flags")
	}
	if options.ilinkLogin && len(fs.Args()) > 0 {
		return cliOptions{}, nil, fmt.Errorf("--ilink-login does not accept a task")
	}
	if options.subagentRun != "" && strings.TrimSpace(options.subagentLease) == "" {
		return cliOptions{}, nil, fmt.Errorf("--subagent-run requires --subagent-lease")
	}
	if options.subagentLease != "" && options.subagentRun == "" {
		return cliOptions{}, nil, fmt.Errorf("--subagent-lease requires --subagent-run")
	}
	if options.subagentRun != "" && (options.background || options.server || options.sessionRun || options.serverRun || options.resumeRequested || effectiveSessionID(options) != "" || len(fs.Args()) > 0) {
		return cliOptions{}, nil, fmt.Errorf("--subagent-run cannot be combined with other execution flags or a task")
	}
	if options.ilinkStatus && len(fs.Args()) > 0 {
		return cliOptions{}, nil, fmt.Errorf("--ilink-status does not accept a task")
	}
	if (options.server || options.serverRun) && len(fs.Args()) > 0 {
		return cliOptions{}, nil, fmt.Errorf("server mode does not accept a task")
	}
	return options, fs.Args(), nil
}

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

func runInBackground(stdout, stderr io.Writer, deps runDeps, ws *workspace.Workspace, options cliOptions, taskArgs []string) int {
	task := strings.Join(taskArgs, " ")
	if strings.TrimSpace(task) == "" {
		fmt.Fprintln(stderr, "background mode requires a task")
		return 1
	}

	sessionOptions := session.DefaultOptions()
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

	executable, err := deps.executable()
	if err != nil {
		if markErr := savedSession.MarkFailed(err); markErr != nil {
			fmt.Fprintf(stderr, "mark session failed: %v\n", markErr)
		}
		fmt.Fprintln(stderr, err)
		return 1
	}

	childArgs := []string{"--session-run", "--session-id", savedSession.ID()}
	childArgs = append(childArgs, taskArgs...)

	if err := deps.startBackground(executable, childArgs, ws.Root, savedSession.OutputPath()); err != nil {
		if markErr := savedSession.MarkFailed(err); markErr != nil {
			fmt.Fprintf(stderr, "mark session failed: %v\n", markErr)
		}
		fmt.Fprintln(stderr, err)
		return 1
	}

	fmt.Fprintf(stdout, "session_id: %s\nsession_dir: %s\noutput_log: %s\n", savedSession.ID(), savedSession.Dir(), savedSession.OutputPath())
	return 0
}

func runForeground(ctx context.Context, stdout, stderr io.Writer, getenv func(string) string, ws *workspace.Workspace, systemPrompt, task string, options cliOptions) int {
	herdrReporter := newHerdrReporter(getenv, options)
	defer herdrReporter.Close()
	herdrReporter.Report("working", effectiveSessionID(options))
	if effectiveSessionID(options) != "" && strings.TrimSpace(task) == "" {
		fmt.Fprintln(stderr, "resume requires a follow-up task")
		return 1
	}

	llmConfig := runtimeConfigFromSources(getenv, ws.AgentDir())
	promptSections, promptErr := ws.BuildPromptSections("")
	if promptErr != nil {
		fmt.Fprintln(stderr, promptErr)
		return 1
	}
	stablePrompt := agent.NewPromptSnapshot(promptSections.Stable, "", llmConfig.Model, llmConfig.APIType)

	var (
		conversation *appruntime.Conversation
		outputWriter io.Writer = stdout
		errorWriter  io.Writer = stderr
		logFile      *os.File
		err          error
	)

	sessionID := effectiveSessionID(options)
	{
		var createOptions *session.CreateOptions
		if sessionID == "" {
			createOptions = &session.CreateOptions{Task: task, Background: options.sessionRun}
		}
		sessionOptions := session.Options{TranscriptMode: llmConfig.SessionTranscriptMode, OutputMaxBytes: llmConfig.SessionOutputMaxBytes, AgentDir: ws.AgentDir()}
		conversation, err = appruntime.PrepareConversationWithPrompt(session.NewStore(ws.Root, sessionOptions), sessionID, createOptions, stablePrompt, func() (string, error) {
			return promptSections.SessionContext, nil
		})
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		defer func() {
			if logFile != nil {
				// Best-effort close of the session log file on exit.
				_ = logFile.Close()
			}
			if trimErr := conversation.Session.TrimOutputLog(); trimErr != nil {
				fmt.Fprintf(stderr, "trim session output: %v\n", trimErr)
			}
		}()

		if !options.sessionRun {
			logFile, err = conversation.Session.OpenOutputFile()
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			timestampedLogFile := logging.NewTimestampWriter(logFile)
			outputWriter = io.MultiWriter(stdout, timestampedLogFile)
			errorWriter = io.MultiWriter(stderr, timestampedLogFile)
		}
	}
	systemPrompt = conversation.Prompt.Combined()
	herdrReporter.Report("working", conversation.Session.ID())
	mode := "foreground"
	if options.sessionRun {
		mode = "background"
	}
	fmt.Fprintf(errorWriter, "[Session] id=%s mode=%s\n", conversation.Session.ID(), mode)

	runtime := appruntime.Factory{
		Config:          llmConfig,
		WorkspaceRoot:   ws.Root,
		AgentDir:        ws.AgentDir(),
		MemoryDir:       ws.WorkspaceMemoryDir(),
		GlobalMemoryDir: ws.GlobalMemoryDir(),
		Getenv:          getenv,
		MCPConfigPaths:  ws.MCPConfigPaths(),
		LogWriter:       errorWriter,
	}.Build(ctx)
	var runRecorder *apptrace.Recorder
	if runtime.RunTraceEnabled {
		var traceErr error
		runRecorder, traceErr = apptrace.NewStore(ws.Root).Create(conversation.Session.ID(), apptrace.NewID("turn"), "", "agent", runtime.Model, systemPrompt)
		if traceErr != nil {
			fmt.Fprintf(errorWriter, "trace create failed: %v\n", traceErr)
		}
	}
	if runRecorder != nil {
		_ = conversation.Session.SetLastRunID(runRecorder.RunID())
		ctx = apptrace.WithRunID(ctx, runRecorder.RunID())
	}
	app := agent.NewWithOptions(runtime.Client, runtime.Model, agent.Options{
		EnableNativeWebSearch:   true,
		Prompt:                  conversation.Prompt,
		APIType:                 runtime.APIType,
		Stream:                  true,
		TokenSink:               io.Discard, // The CLI prints the complete reply after the turn.
		LogWriter:               outputWriter,
		ProgressWriter:          stdout,
		ToolDefinitions:         runtime.Catalog.Definitions(),
		Functions:               runtime.Catalog.Registry(),
		Recorder:                conversation.Recorder(),
		WorkspaceRoot:           runtime.WorkspaceRoot,
		Context:                 runtime.Context,
		BashJobs:                runtime.BashJobs,
		InvestigationRoundLimit: runtime.InvestigationRoundLimit,
		Trace:                   runRecorder,
	})

	if strings.TrimSpace(task) != "" {
		if err := conversation.AddUserMessage(task); err != nil {
			fmt.Fprintln(errorWriter, err)
			return 1
		}
	}

	var turnUsage agent.LiveTokenUsage
	ctx = agent.WithLiveTokenUsage(ctx, func(usage agent.LiveTokenUsage) {
		turnUsage = usage
	})
	turnResult, err := app.RunTurn(ctx, conversation.Messages, runtime.MaxIterations)
	result, updatedMessages := turnResult.Reply, turnResult.Messages
	writeTurnTokenUsage(outputWriter, turnUsage)
	err = persistTurnWorkingContext(conversation, updatedMessages, err, errorWriter)
	if err != nil {
		if runRecorder != nil {
			_ = runRecorder.Finish("", err)
		}
		if markErr := conversation.MarkFailed(err); markErr != nil {
			fmt.Fprintf(errorWriter, "mark session failed: %v\n", markErr)
		}
		fmt.Fprintln(errorWriter, err)
		return 1
	}

	if markErr := markTurnEnded(conversation, turnResult.Outcome); markErr != nil {
		fmt.Fprintf(errorWriter, "mark session completed: %v\n", markErr)
	}
	if runRecorder != nil {
		_ = runRecorder.Finish(result, nil)
	}

	fmt.Fprintln(outputWriter, result)
	return 0
}

// markTurnEnded persists the agent's real outcome so blocked or limited turns
// (e.g. investigation_stalled) are not recorded as completed.
func markTurnEnded(conversation *appruntime.Conversation, outcome turn.Outcome) error {
	if conversation == nil || conversation.Session == nil {
		return nil
	}
	return conversation.Session.MarkTurnEnded(outcome)
}

// persistTurnWorkingContext saves the working history returned by the agent as-is.
// The built-in agent already manages context (including summaries), so success and
// failure alike must keep it; re-pruning here would drop investigation results and
// fall back to a stale summary.
func persistTurnWorkingContext(conversation *appruntime.Conversation, updatedMessages []map[string]any, runErr error, errorWriter io.Writer) error {
	if len(updatedMessages) == 0 {
		return runErr
	}
	conversation.Messages = updatedMessages
	saveErr := conversation.SaveWorkingContext()
	if saveErr == nil {
		return runErr
	}
	if runErr == nil {
		return saveErr
	}
	fmt.Fprintf(errorWriter, "save working context: %v\n", saveErr)
	return runErr
}

func (options cliOptions) usesTUI(task string) bool {
	return strings.TrimSpace(task) == "" && !options.acp && !options.doctor && !options.background &&
		!options.server && !options.serverRun && !options.sessionRun &&
		!options.ilinkLogin && !options.ilinkStatus && options.subagentRun == ""
}

func effectiveSessionID(options cliOptions) string {
	if options.sessionID != "" {
		return options.sessionID
	}
	return options.resumeID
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
