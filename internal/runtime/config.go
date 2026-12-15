package runtime

import (
	"strconv"
	"strings"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/modelcatalog"
	"bqagent/internal/session"
	"bqagent/internal/tools"
)

const (
	defaultBashYieldTimeout  = 30 * time.Second
	defaultBashMaxConcurrent = 3
)

type Config struct {
	ProviderID                       string
	ModelDisplayNames                modelcatalog.Names
	APIType                          agent.APIType
	APIKey                           string
	BaseURL                          string
	Model                            string
	Models                           []string
	StreamIdleTimeout                time.Duration
	StreamProgressTimeout            time.Duration
	MaxIterations                    int
	InvestigationRoundLimit          int
	RunTraceEnabled                  bool
	TaskToolEnabled                  bool
	DeliveryReviewEnabled            bool
	SessionTranscriptMode            session.TranscriptMode
	SessionOutputMaxBytes            int64
	BashOutputMaxBytes               int64
	BashJobs                         tools.BashJobOptions
	ReadFileMaxBytes                 int64
	SearchProvider                   string
	SearchAPIKey                     string
	SearchBaseURL                    string
	NativeWebSearch                  string
	ContextManagementEnabled         bool
	ContextMaxInputTokens            int
	ContextCompressionTriggerTokens  int
	ContextCompressionTriggerPercent int
	ContextTargetInputTokens         int
	ContextResponseReserveTokens     int
	ContextKeepLastTurns             int
	ContextExactCountTriggerPercent  int
	ContextSummarizationEnabled      bool
	ContextSummaryTriggerTokens      int
	ContextSummaryModel              string
}

func ConfigFromEnv(getenv func(string) string) Config {
	defaults := agent.DefaultContextConfig()
	apiType := agent.NormalizeAPIType(firstNonEmpty(getenv("LLM_API_TYPE"), getenv("OPENAI_API_TYPE")))
	apiKey := firstNonEmpty(getenv("LLM_API_KEY"), getenv("OPENAI_API_KEY"))
	baseURL := firstNonEmpty(getenv("LLM_BASE_URL"), getenv("OPENAI_BASE_URL"))
	model := firstNonEmpty(getenv("LLM_MODEL"), getenv("OPENAI_MODEL"))
	if apiType == agent.APITypeAnthropic {
		apiKey = firstNonEmpty(getenv("LLM_API_KEY"), getenv("ANTHROPIC_API_KEY"), getenv("OPENAI_API_KEY"))
		baseURL = firstNonEmpty(getenv("LLM_BASE_URL"), getenv("ANTHROPIC_BASE_URL"), getenv("OPENAI_BASE_URL"))
		model = firstNonEmpty(getenv("LLM_MODEL"), getenv("ANTHROPIC_MODEL"), getenv("OPENAI_MODEL"))
	}
	model = agent.EffectiveModel(model)
	searchProvider := searchProviderFromEnv(getenv)
	searchAPIKey := firstNonEmpty(getenv("SEARCH_API_KEY"), getenv("FIRECRAWL_API_KEY"))
	searchBaseURL := firstNonEmpty(getenv("SEARCH_BASE_URL"), getenv("FIRECRAWL_BASE_URL"))
	contextMax := envInt(getenv("CONTEXT_MAX_INPUT_TOKENS"), defaults.MaxInputTokens)
	contextReserve := envInt(getenv("CONTEXT_RESPONSE_RESERVE_TOKENS"), defaults.ResponseReserveTokens)
	contextPercent := envPercent(getenv("CONTEXT_COMPRESSION_TRIGGER_PERCENT"), agent.DefaultContextCompressionPercent)
	contextTrigger := contextCompressionTrigger(getenv("CONTEXT_COMPRESSION_TRIGGER_TOKENS"), contextMax, contextReserve, contextPercent)
	contextSummaryTrigger := envPositiveInt(getenv("CONTEXT_SUMMARY_TRIGGER_TOKENS"), contextTrigger)
	return Config{
		APIType:                 apiType,
		APIKey:                  apiKey,
		BaseURL:                 baseURL,
		Model:                   model,
		Models:                  splitEnvList(getenv("LLM_MODELS")),
		StreamIdleTimeout:       envDurationAllowZero(getenv("LLM_STREAM_IDLE_TIMEOUT"), agent.DefaultStreamIdleTimeout),
		StreamProgressTimeout:   envDurationAllowZero(getenv("LLM_STREAM_PROGRESS_TIMEOUT"), agent.DefaultStreamProgressTimeout),
		MaxIterations:           envInt(getenv("AGENT_MAX_ITERATIONS"), agent.DefaultMaxIterations),
		InvestigationRoundLimit: investigationRoundLimitFromEnv(getenv("AGENT_INVESTIGATION_ROUND_LIMIT")),
		RunTraceEnabled:         envBool(getenv("RUN_TRACE_ENABLED"), false),
		TaskToolEnabled:         envBool(getenv("ENABLE_TASK_TOOL"), false),
		DeliveryReviewEnabled:   envBool(getenv("ENABLE_DELIVERY_REVIEW"), false),
		SessionTranscriptMode:   session.NormalizeTranscriptMode(getenv("SESSION_TRANSCRIPT_MODE")),
		SessionOutputMaxBytes:   envInt64(getenv("SESSION_OUTPUT_MAX_BYTES"), session.DefaultOutputMaxBytes),
		BashOutputMaxBytes:      envPositiveInt64(getenv("BASH_OUTPUT_MAX_BYTES"), tools.DefaultBashOutputMaxBytes),
		BashJobs: tools.BashJobOptions{
			YieldTimeout:  envPositiveDuration(getenv("BASH_YIELD_TIMEOUT"), defaultBashYieldTimeout),
			MaxTimeout:    envNonNegativeDuration(getenv("BASH_MAX_TIMEOUT"), 0),
			MaxConcurrent: envPositiveInt(getenv("BASH_MAX_CONCURRENT"), defaultBashMaxConcurrent),
		},
		ReadFileMaxBytes:                 envPositiveInt64(getenv("READ_FILE_MAX_BYTES"), tools.DefaultReadFileMaxBytes),
		SearchProvider:                   searchProvider,
		SearchAPIKey:                     searchAPIKey,
		SearchBaseURL:                    searchBaseURL,
		NativeWebSearch:                  strings.TrimSpace(getenv("AGENT_NATIVE_WEB_SEARCH")),
		ContextManagementEnabled:         envBool(getenv("CONTEXT_MANAGEMENT_ENABLED"), defaults.Enabled),
		ContextMaxInputTokens:            contextMax,
		ContextCompressionTriggerTokens:  contextTrigger,
		ContextCompressionTriggerPercent: contextPercent,
		ContextTargetInputTokens:         envInt(getenv("CONTEXT_TARGET_INPUT_TOKENS"), defaults.TargetInputTokens),
		ContextResponseReserveTokens:     contextReserve,
		ContextKeepLastTurns:             envInt(getenv("CONTEXT_KEEP_LAST_TURNS"), defaults.KeepLastTurns),
		ContextExactCountTriggerPercent:  envInt(getenv("CONTEXT_EXACT_COUNT_TRIGGER_PERCENT"), defaults.ExactCountTriggerPercent),
		ContextSummarizationEnabled:      envBool(getenv("CONTEXT_SUMMARIZATION_ENABLED"), defaults.SummarizationEnabled),
		ContextSummaryTriggerTokens:      contextSummaryTrigger,
		ContextSummaryModel:              getenv("CONTEXT_SUMMARY_MODEL"),
	}
}

// investigationRoundLimitFromEnv returns the agent option value: 0 in the
// environment disables the reminder (a negative option), and unset or invalid
// values select the default.
func investigationRoundLimitFromEnv(raw string) int {
	parsed := envInt(raw, agent.DefaultInvestigationRoundLimit)
	switch {
	case parsed == 0:
		return -1
	case parsed < 0:
		return agent.DefaultInvestigationRoundLimit
	default:
		return parsed
	}
}

// envPercent parses a percentage in 1..100; invalid values fall back.
func envPercent(raw string, fallback int) int {
	parsed := envInt(raw, fallback)
	if parsed < 1 || parsed > 100 {
		return fallback
	}
	return parsed
}

// contextCompressionTrigger mirrors the agent's normalization: total<=0 uses
// the default budget, reserve<0 becomes 0, reserve>=total becomes total/4. It
// returns an explicit positive trigger override or the percentage derivation,
// both clamped to total-reserve.
func contextCompressionTrigger(raw string, total, reserve, percent int) int {
	if total <= 0 {
		total = agent.DefaultContextMaxInputTokens
	}
	if reserve < 0 {
		reserve = 0
	}
	if reserve >= total {
		reserve = total / 4
	}
	trigger := envPositiveInt(raw, 0)
	if trigger <= 0 {
		// Quotient/remainder form avoids int overflow on large budgets.
		trigger = (total/100)*percent + total%100*percent/100
	}
	return min(trigger, total-reserve)
}

func searchProviderFromEnv(getenv func(string) string) string {
	if firstNonEmpty(getenv("SEARCH_API_KEY"), getenv("SEARCH_BASE_URL")) != "" {
		return "tavily"
	}
	if firstNonEmpty(getenv("FIRECRAWL_API_KEY"), getenv("FIRECRAWL_BASE_URL")) != "" {
		return "firecrawl"
	}
	return "tavily"
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func splitEnvList(raw string) []string {
	values := make([]string, 0)
	for _, value := range strings.Split(raw, ",") {
		value = strings.TrimSpace(value)
		if value != "" {
			values = append(values, value)
		}
	}
	return values
}

func envBool(raw string, fallback bool) bool {
	text := strings.TrimSpace(raw)
	if text == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(text)
	if err != nil {
		return fallback
	}
	return parsed
}

func envInt(raw string, fallback int) int {
	text := strings.TrimSpace(raw)
	if text == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(text)
	if err != nil {
		return fallback
	}
	return parsed
}

func envInt64(raw string, fallback int64) int64 {
	text := strings.TrimSpace(raw)
	if text == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(text, 10, 64)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}

func envPositiveInt64(raw string, fallback int64) int64 {
	text := strings.TrimSpace(raw)
	if text == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(text, 10, 64)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func envPositiveDuration(raw string, fallback time.Duration) time.Duration {
	parsed, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func envNonNegativeDuration(raw string, fallback time.Duration) time.Duration {
	text := strings.TrimSpace(raw)
	if text == "0" {
		return 0
	}
	parsed, err := time.ParseDuration(text)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}

func envPositiveInt(raw string, fallback int) int {
	parsed, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func envDurationAllowZero(raw string, fallback time.Duration) time.Duration {
	text := strings.TrimSpace(raw)
	if text == "" {
		return fallback
	}
	if text == "0" {
		return 0
	}
	parsed, err := time.ParseDuration(text)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}
