package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/session"
)

func TestFactoryBuildDoesNotInitializeUnusedWorkspaceMemory(t *testing.T) {
	root := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), ".agent")
	runtime := Factory{
		Config:        Config{},
		WorkspaceRoot: root,
		AgentDir:      agentDir,
		MemoryDir:     filepath.Join(root, ".agent", "memory"),
		Getenv:        func(string) string { return "" },
	}.Build(context.Background())

	if runtime.Memory == nil {
		t.Fatal("runtime memory store is nil")
	}
	if runtime.SessionOptions.AgentDir != agentDir {
		t.Fatalf("session agent dir = %q, want %q", runtime.SessionOptions.AgentDir, agentDir)
	}
	if _, err := os.Stat(filepath.Join(root, ".agent")); !os.IsNotExist(err) {
		t.Fatalf("building a runtime initialized workspace .agent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agentDir, "memory")); !os.IsNotExist(err) {
		t.Fatalf("building a runtime initialized global memory: %v", err)
	}
}

func TestFactoryBuildRoutesMemoryTargetGlobal(t *testing.T) {
	workspaceMemory := filepath.Join(t.TempDir(), "workspace-memory")
	globalMemory := filepath.Join(t.TempDir(), "global-memory")
	runtime := Factory{
		Config:          Config{},
		WorkspaceRoot:   t.TempDir(),
		AgentDir:        filepath.Join(t.TempDir(), ".agent"),
		MemoryDir:       workspaceMemory,
		GlobalMemoryDir: globalMemory,
		Getenv:          func(string) string { return "" },
	}.Build(context.Background())

	memory := runtime.Catalog.Registry()["memory"]
	if memory == nil {
		t.Fatal("catalog missing memory")
	}
	result, err := memory(context.Background(), map[string]any{
		"action": "add", "kind": "user_preference", "content": "用户在北京", "target": "global",
	})
	if err != nil {
		t.Fatalf("memory add: %v", err)
	}
	if !strings.Contains(result, `"target": "global"`) {
		t.Fatalf("result = %s, want target=global", result)
	}
	if _, err := os.Stat(filepath.Join(globalMemory, "entries.jsonl")); err != nil {
		t.Fatalf("global entries missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspaceMemory, "entries.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("workspace entries should not exist: %v", err)
	}
}

func TestConfigFromEnvUsesContextDefaults(t *testing.T) {
	config := ConfigFromEnv(func(string) string { return "" })
	defaults := agent.DefaultContextConfig()
	if config.RunTraceEnabled {
		t.Fatal("RunTraceEnabled = true, want false by default")
	}

	if config.ContextManagementEnabled != defaults.Enabled {
		t.Fatalf("ContextManagementEnabled = %t, want %t", config.ContextManagementEnabled, defaults.Enabled)
	}
	if config.MaxIterations != agent.DefaultMaxIterations {
		t.Fatalf("MaxIterations = %d, want %d", config.MaxIterations, agent.DefaultMaxIterations)
	}
	if config.ContextMaxInputTokens != defaults.MaxInputTokens {
		t.Fatalf("ContextMaxInputTokens = %d, want %d", config.ContextMaxInputTokens, defaults.MaxInputTokens)
	}
	if defaults.CompressionTriggerTokens != 0 || defaults.CompressionTriggerPercent != 85 {
		t.Fatalf("agent defaults trigger = %d percent %d, want 0/85", defaults.CompressionTriggerTokens, defaults.CompressionTriggerPercent)
	}
	if config.ContextCompressionTriggerTokens != 170000 || config.ContextCompressionTriggerPercent != 85 {
		t.Fatalf("compression trigger = %d percent %d, want derived 170000/85", config.ContextCompressionTriggerTokens, config.ContextCompressionTriggerPercent)
	}
	if config.ContextTargetInputTokens != defaults.TargetInputTokens {
		t.Fatalf("ContextTargetInputTokens = %d, want %d", config.ContextTargetInputTokens, defaults.TargetInputTokens)
	}
	if config.ContextResponseReserveTokens != defaults.ResponseReserveTokens {
		t.Fatalf("ContextResponseReserveTokens = %d, want %d", config.ContextResponseReserveTokens, defaults.ResponseReserveTokens)
	}
	if config.ContextKeepLastTurns != defaults.KeepLastTurns {
		t.Fatalf("ContextKeepLastTurns = %d, want %d", config.ContextKeepLastTurns, defaults.KeepLastTurns)
	}
	if config.ContextExactCountTriggerPercent != defaults.ExactCountTriggerPercent {
		t.Fatalf("ContextExactCountTriggerPercent = %d, want %d", config.ContextExactCountTriggerPercent, defaults.ExactCountTriggerPercent)
	}
	if config.ContextSummarizationEnabled != defaults.SummarizationEnabled {
		t.Fatalf("ContextSummarizationEnabled = %t, want %t", config.ContextSummarizationEnabled, defaults.SummarizationEnabled)
	}
	if config.ContextSummaryTriggerTokens != config.ContextCompressionTriggerTokens {
		t.Fatalf("ContextSummaryTriggerTokens = %d, want follow trigger %d", config.ContextSummaryTriggerTokens, config.ContextCompressionTriggerTokens)
	}
	if config.ContextSummaryModel != defaults.SummaryModel {
		t.Fatalf("ContextSummaryModel = %q, want %q", config.ContextSummaryModel, defaults.SummaryModel)
	}
}

func TestContextThresholdOverridesReachRuntime(t *testing.T) {
	values := map[string]string{
		"CONTEXT_MAX_INPUT_TOKENS":           "164000",
		"CONTEXT_COMPRESSION_TRIGGER_TOKENS": "160000",
		"CONTEXT_TARGET_INPUT_TOKENS":        "12000",
		"CONTEXT_SUMMARY_TRIGGER_TOKENS":     "160000",
	}
	config := ConfigFromEnv(func(key string) string { return values[key] })
	runtime := (Factory{Config: config, WorkspaceRoot: t.TempDir(), AgentDir: t.TempDir(), Getenv: func(string) string { return "" }}).Build(context.Background())
	if runtime.Context.MaxInputTokens != 164000 || runtime.Context.CompressionTriggerTokens != 160000 || runtime.Context.TargetInputTokens != 12000 || runtime.Context.SummaryTriggerTokens != 160000 {
		t.Fatalf("runtime lost context overrides: %+v", runtime.Context)
	}
}

func TestConfigFromEnvUsesSessionStorageDefaultsAndOverrides(t *testing.T) {
	defaults := ConfigFromEnv(func(string) string { return "" })
	if defaults.SessionTranscriptMode != session.TranscriptModeCompact || defaults.SessionOutputMaxBytes != session.DefaultOutputMaxBytes {
		t.Fatalf("session defaults = mode %q bytes %d", defaults.SessionTranscriptMode, defaults.SessionOutputMaxBytes)
	}
	overrides := ConfigFromEnv(func(key string) string {
		switch key {
		case "SESSION_TRANSCRIPT_MODE":
			return "full"
		case "SESSION_OUTPUT_MAX_BYTES":
			return "0"
		default:
			return ""
		}
	})
	if overrides.SessionTranscriptMode != session.TranscriptModeFull || overrides.SessionOutputMaxBytes != 0 {
		t.Fatalf("session overrides = mode %q bytes %d", overrides.SessionTranscriptMode, overrides.SessionOutputMaxBytes)
	}
	invalid := ConfigFromEnv(func(key string) string {
		switch key {
		case "SESSION_TRANSCRIPT_MODE":
			return "invalid"
		case "SESSION_OUTPUT_MAX_BYTES":
			return "-1"
		default:
			return ""
		}
	})
	if invalid.SessionTranscriptMode != session.TranscriptModeCompact || invalid.SessionOutputMaxBytes != session.DefaultOutputMaxBytes {
		t.Fatalf("invalid session config = mode %q bytes %d", invalid.SessionTranscriptMode, invalid.SessionOutputMaxBytes)
	}
}

func TestConfigFromEnvUsesToolOutputLimitDefaultsAndOverrides(t *testing.T) {
	defaults := ConfigFromEnv(func(string) string { return "" })
	if defaults.BashOutputMaxBytes != 1<<20 || defaults.ReadFileMaxBytes != 1<<20 {
		t.Fatalf("tool output defaults = bash %d read %d, want 1048576 each", defaults.BashOutputMaxBytes, defaults.ReadFileMaxBytes)
	}

	overrides := ConfigFromEnv(func(key string) string {
		switch key {
		case "BASH_OUTPUT_MAX_BYTES":
			return "123"
		case "READ_FILE_MAX_BYTES":
			return "456"
		default:
			return ""
		}
	})
	if overrides.BashOutputMaxBytes != 123 || overrides.ReadFileMaxBytes != 456 {
		t.Fatalf("tool output overrides = bash %d read %d", overrides.BashOutputMaxBytes, overrides.ReadFileMaxBytes)
	}

	invalid := ConfigFromEnv(func(key string) string {
		switch key {
		case "BASH_OUTPUT_MAX_BYTES":
			return "0"
		case "READ_FILE_MAX_BYTES":
			return "-1"
		default:
			return ""
		}
	})
	if invalid.BashOutputMaxBytes != 1<<20 || invalid.ReadFileMaxBytes != 1<<20 {
		t.Fatalf("invalid tool limits = bash %d read %d, want defaults", invalid.BashOutputMaxBytes, invalid.ReadFileMaxBytes)
	}
}

func TestConfigFromEnvBashJobs(t *testing.T) {
	defaults := ConfigFromEnv(func(string) string { return "" })
	if defaults.BashJobs.YieldTimeout != 30*time.Second || defaults.BashJobs.MaxTimeout != 0 || defaults.BashJobs.MaxConcurrent != 3 {
		t.Fatalf("bash job defaults = %+v", defaults.BashJobs)
	}
	set := ConfigFromEnv(func(key string) string {
		return map[string]string{"BASH_YIELD_TIMEOUT": "5s", "BASH_MAX_TIMEOUT": "2m", "BASH_MAX_CONCURRENT": "2"}[key]
	})
	if set.BashJobs.YieldTimeout != 5*time.Second || set.BashJobs.MaxTimeout != 2*time.Minute || set.BashJobs.MaxConcurrent != 2 {
		t.Fatalf("bash job overrides = %+v", set.BashJobs)
	}
	invalid := ConfigFromEnv(func(key string) string {
		return map[string]string{"BASH_YIELD_TIMEOUT": "0", "BASH_MAX_TIMEOUT": "-1s", "BASH_MAX_CONCURRENT": "0"}[key]
	})
	if invalid.BashJobs.YieldTimeout != 30*time.Second || invalid.BashJobs.MaxTimeout != 0 || invalid.BashJobs.MaxConcurrent != 3 {
		t.Fatalf("invalid bash jobs = %+v", invalid.BashJobs)
	}
}

func TestConfigFromEnvEnablesRunTrace(t *testing.T) {
	config := ConfigFromEnv(func(key string) string {
		if key == "RUN_TRACE_ENABLED" {
			return "true"
		}
		return ""
	})
	if !config.RunTraceEnabled {
		t.Fatal("RunTraceEnabled = false, want true")
	}
}

func TestConfigFromEnvTaskToolDefaultsOffAndEnablesExplicitly(t *testing.T) {
	for value, want := range map[string]bool{"": false, "false": false, "garbage": false, "true": true} {
		config := ConfigFromEnv(func(key string) string {
			if key == "ENABLE_TASK_TOOL" {
				return value
			}
			return ""
		})
		if config.TaskToolEnabled != want {
			t.Fatalf("ENABLE_TASK_TOOL=%q: TaskToolEnabled = %v, want %v", value, config.TaskToolEnabled, want)
		}
	}
}

func TestConfigFromEnvDeliveryReviewDefaultsOffAndEnablesExplicitly(t *testing.T) {
	for value, want := range map[string]bool{"": false, "false": false, "garbage": false, "true": true, "1": true} {
		config := ConfigFromEnv(envMap(map[string]string{"ENABLE_DELIVERY_REVIEW": value}))
		if config.DeliveryReviewEnabled != want {
			t.Fatalf("ENABLE_DELIVERY_REVIEW=%q: DeliveryReviewEnabled = %v, want %v", value, config.DeliveryReviewEnabled, want)
		}
	}
}

func TestConfigFromEnvFallsBackOnInvalidContextValues(t *testing.T) {
	config := ConfigFromEnv(func(key string) string {
		switch key {
		case "CONTEXT_MANAGEMENT_ENABLED":
			return "not-bool"
		case "AGENT_MAX_ITERATIONS":
			return "bad"
		case "CONTEXT_MAX_INPUT_TOKENS":
			return "bad"
		case "CONTEXT_COMPRESSION_TRIGGER_TOKENS", "CONTEXT_COMPRESSION_TRIGGER_PERCENT", "CONTEXT_TARGET_INPUT_TOKENS":
			return "bad"
		case "CONTEXT_RESPONSE_RESERVE_TOKENS":
			return "bad"
		case "CONTEXT_KEEP_LAST_TURNS":
			return "bad"
		case "CONTEXT_EXACT_COUNT_TRIGGER_PERCENT":
			return "bad"
		case "CONTEXT_SUMMARIZATION_ENABLED":
			return "not-bool"
		case "CONTEXT_SUMMARY_TRIGGER_TOKENS":
			return "bad"
		default:
			return ""
		}
	})
	defaults := agent.DefaultContextConfig()

	if config.ContextManagementEnabled != defaults.Enabled {
		t.Fatalf("ContextManagementEnabled = %t, want fallback %t", config.ContextManagementEnabled, defaults.Enabled)
	}
	if config.MaxIterations != agent.DefaultMaxIterations {
		t.Fatalf("MaxIterations = %d, want fallback %d", config.MaxIterations, agent.DefaultMaxIterations)
	}
	if config.ContextMaxInputTokens != defaults.MaxInputTokens {
		t.Fatalf("ContextMaxInputTokens = %d, want fallback %d", config.ContextMaxInputTokens, defaults.MaxInputTokens)
	}
	if defaults.CompressionTriggerTokens != 0 || defaults.CompressionTriggerPercent != 85 {
		t.Fatalf("agent defaults trigger = %d percent %d, want 0/85", defaults.CompressionTriggerTokens, defaults.CompressionTriggerPercent)
	}
	if config.ContextCompressionTriggerTokens != 170000 || config.ContextCompressionTriggerPercent != 85 {
		t.Fatalf("compression trigger = %d percent %d, want derived 170000/85", config.ContextCompressionTriggerTokens, config.ContextCompressionTriggerPercent)
	}
	if config.ContextTargetInputTokens != defaults.TargetInputTokens {
		t.Fatalf("ContextTargetInputTokens = %d, want fallback %d", config.ContextTargetInputTokens, defaults.TargetInputTokens)
	}
	if config.ContextResponseReserveTokens != defaults.ResponseReserveTokens {
		t.Fatalf("ContextResponseReserveTokens = %d, want fallback %d", config.ContextResponseReserveTokens, defaults.ResponseReserveTokens)
	}
	if config.ContextKeepLastTurns != defaults.KeepLastTurns {
		t.Fatalf("ContextKeepLastTurns = %d, want fallback %d", config.ContextKeepLastTurns, defaults.KeepLastTurns)
	}
	if config.ContextExactCountTriggerPercent != defaults.ExactCountTriggerPercent {
		t.Fatalf("ContextExactCountTriggerPercent = %d, want fallback %d", config.ContextExactCountTriggerPercent, defaults.ExactCountTriggerPercent)
	}
	if config.ContextSummarizationEnabled != defaults.SummarizationEnabled {
		t.Fatalf("ContextSummarizationEnabled = %t, want fallback %t", config.ContextSummarizationEnabled, defaults.SummarizationEnabled)
	}
	if config.ContextSummaryTriggerTokens != 170000 {
		t.Fatalf("ContextSummaryTriggerTokens = %d, want fallback 170000", config.ContextSummaryTriggerTokens)
	}
}

func envMap(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestContextTriggerDerivesFromTotalBudgetAndPercent(t *testing.T) {
	config := ConfigFromEnv(envMap(map[string]string{"CONTEXT_MAX_INPUT_TOKENS": "100000"}))
	if config.ContextCompressionTriggerTokens != 85000 || config.ContextSummaryTriggerTokens != 85000 {
		t.Fatalf("total change trigger/summary = %d/%d, want 85000", config.ContextCompressionTriggerTokens, config.ContextSummaryTriggerTokens)
	}
	config = ConfigFromEnv(envMap(map[string]string{"CONTEXT_COMPRESSION_TRIGGER_PERCENT": "50"}))
	if config.ContextCompressionTriggerTokens != 100000 || config.ContextCompressionTriggerPercent != 50 || config.ContextSummaryTriggerTokens != 100000 {
		t.Fatalf("percent change = %+v", config)
	}
	config = ConfigFromEnv(envMap(map[string]string{"CONTEXT_COMPRESSION_TRIGGER_PERCENT": "100"}))
	if config.ContextCompressionTriggerTokens != 196000 {
		t.Fatalf("100%% trigger = %d, want capped 196000", config.ContextCompressionTriggerTokens)
	}
}

func TestContextTriggerInvalidPercentFallsBack(t *testing.T) {
	for _, raw := range []string{"0", "101", "-5", "abc"} {
		config := ConfigFromEnv(envMap(map[string]string{"CONTEXT_COMPRESSION_TRIGGER_PERCENT": raw}))
		if config.ContextCompressionTriggerPercent != 85 || config.ContextCompressionTriggerTokens != 170000 {
			t.Fatalf("percent %q => %d/%d, want 85/170000", raw, config.ContextCompressionTriggerPercent, config.ContextCompressionTriggerTokens)
		}
	}
}

func TestContextExplicitTriggerAndSummaryOverrides(t *testing.T) {
	config := ConfigFromEnv(envMap(map[string]string{"CONTEXT_COMPRESSION_TRIGGER_TOKENS": "150000"}))
	if config.ContextCompressionTriggerTokens != 150000 || config.ContextSummaryTriggerTokens != 150000 {
		t.Fatalf("explicit trigger = %d summary %d", config.ContextCompressionTriggerTokens, config.ContextSummaryTriggerTokens)
	}
	config = ConfigFromEnv(envMap(map[string]string{"CONTEXT_COMPRESSION_TRIGGER_TOKENS": "150000", "CONTEXT_SUMMARY_TRIGGER_TOKENS": "160000"}))
	if config.ContextSummaryTriggerTokens != 160000 {
		t.Fatalf("explicit summary = %d, want 160000", config.ContextSummaryTriggerTokens)
	}
}

func TestContextExplicitTriggerClampedToInputLimitAndSummaryFollows(t *testing.T) {
	config := ConfigFromEnv(envMap(map[string]string{"CONTEXT_COMPRESSION_TRIGGER_TOKENS": "999999"}))
	if config.ContextCompressionTriggerTokens != 196000 || config.ContextSummaryTriggerTokens != 196000 {
		t.Fatalf("clamped trigger/summary = %d/%d, want 196000", config.ContextCompressionTriggerTokens, config.ContextSummaryTriggerTokens)
	}
	config = ConfigFromEnv(envMap(map[string]string{"CONTEXT_MAX_INPUT_TOKENS": "1000", "CONTEXT_RESPONSE_RESERVE_TOKENS": "2000"}))
	if config.ContextCompressionTriggerTokens != 750 {
		t.Fatalf("reserve>=total trigger = %d, want 750", config.ContextCompressionTriggerTokens)
	}
	config = ConfigFromEnv(envMap(map[string]string{"CONTEXT_MAX_INPUT_TOKENS": "0", "CONTEXT_RESPONSE_RESERVE_TOKENS": "-5"}))
	if config.ContextCompressionTriggerTokens != 170000 {
		t.Fatalf("total<=0 trigger = %d, want 170000", config.ContextCompressionTriggerTokens)
	}
}

func TestContextTriggerPercentReachesRuntime(t *testing.T) {
	config := ConfigFromEnv(envMap(map[string]string{"CONTEXT_COMPRESSION_TRIGGER_PERCENT": "60"}))
	runtime := (Factory{Config: config, WorkspaceRoot: t.TempDir(), AgentDir: t.TempDir(), Getenv: func(string) string { return "" }}).Build(context.Background())
	if runtime.Context.CompressionTriggerPercent != 60 || runtime.Context.CompressionTriggerTokens != 120000 || runtime.Context.SummaryTriggerTokens != 120000 {
		t.Fatalf("runtime context = %+v", runtime.Context)
	}
}

func TestConfigFromEnvInvestigationRoundLimit(t *testing.T) {
	for raw, want := range map[string]int{
		"":    agent.DefaultInvestigationRoundLimit,
		"20":  20,
		"0":   -1, // disabled
		"-3":  agent.DefaultInvestigationRoundLimit,
		"abc": agent.DefaultInvestigationRoundLimit,
	} {
		config := ConfigFromEnv(func(key string) string {
			if key == "AGENT_INVESTIGATION_ROUND_LIMIT" {
				return raw
			}
			return ""
		})
		if config.InvestigationRoundLimit != want {
			t.Fatalf("AGENT_INVESTIGATION_ROUND_LIMIT=%q -> %d, want %d", raw, config.InvestigationRoundLimit, want)
		}
	}
}

func TestConfigFromEnvUsesAgentMaxIterations(t *testing.T) {
	config := ConfigFromEnv(func(key string) string {
		if key == "AGENT_MAX_ITERATIONS" {
			return "200"
		}
		return ""
	})

	if config.MaxIterations != 200 {
		t.Fatalf("MaxIterations = %d, want 200", config.MaxIterations)
	}
}

// The iteration cap is a single canonical runaway safety valve (agent.DefaultMaxIterations),
// not a task limit: with auto-compaction the loop continues on a budget-bounded context,
// so the default is intentionally high and shared by every mode.
func TestDefaultMaxIterationsIsHighSafetyValve(t *testing.T) {
	if agent.DefaultMaxIterations != 1000 {
		t.Fatalf("agent.DefaultMaxIterations = %d, want 1000", agent.DefaultMaxIterations)
	}
}
