package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	appruntime "bqagent/internal/runtime"
)

type cliOptions struct {
	version            bool
	acp                bool
	doctor             bool
	doctorActive       bool
	doctorJSON         bool
	background         bool
	server             bool
	ilinkLogin         bool
	ilinkStatus        bool
	listen             string
	serverURL          string
	compactSession     string
	restoreFullSession string
	resumeID           string
	resumeRequested    bool
	sessionID          string
	sessionRun         bool
	serverRun          bool
	subagentRun        string
	subagentLease      string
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
	fs.StringVar(&options.compactSession, "compact-session", "", "备份并将指定的 full 会话转为 compact")
	fs.StringVar(&options.restoreFullSession, "restore-full-session", "", "从已校验的备份恢复尚无后续写入的 full 会话")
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
	useStorage := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "compact-session" || f.Name == "restore-full-session" {
			useStorage = true
		}
	})
	if useStorage && (fs.NFlag() != 1 || len(fs.Args()) != 0 || strings.TrimSpace(options.compactSession+options.restoreFullSession) == "") {
		return cliOptions{}, nil, errors.New("会话存储转换需要单独指定一个会话 ID")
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

func (options cliOptions) usesTUI(task string) bool {
	return options.compactSession == "" && options.restoreFullSession == "" && strings.TrimSpace(task) == "" && !options.acp && !options.doctor && !options.background &&
		!options.server && !options.serverRun && !options.sessionRun &&
		!options.ilinkLogin && !options.ilinkStatus && options.subagentRun == ""
}

func effectiveSessionID(options cliOptions) string {
	if options.sessionID != "" {
		return options.sessionID
	}
	return options.resumeID
}
