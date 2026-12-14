package server

import (
	"io"
	"math"

	"bqagent/internal/agent"
	"bqagent/internal/extagent"
	"bqagent/internal/turn"
)

type FileAttachment struct {
	Name string
	Data []byte
	Path string
}

type TurnRequest struct {
	queuedCompact       bool
	queuedMessage       bool
	queuedBinding       string
	queuedTierInherited bool
	queuedBlob          string
	TaskRelation        turn.Relation `json:"task_relation,omitempty"`
	// WorkspaceID routes WebUI control requests to a workspace-specific service.
	// A Service itself ignores this field after routing.
	WorkspaceID string `json:"workspace_id,omitempty"`
	SessionID   string `json:"session_id"`
	Message     string `json:"message"`
	// TurnID identifies one in-flight conversation turn. Any caller/channel can
	// provide it and later cancel the whole turn through Service.StopTurn.
	TurnID string `json:"turn_id,omitempty"`
	// PeerKey identifies the async channel peer that owns this turn. It is used
	// for control commands such as /stop and is not accepted from HTTP JSON.
	PeerKey string `json:"-"`
	// Images are decoded inbound images attached to this turn. They are set by
	// channels (e.g. iLink) and sent to the model as a multimodal user message.
	Images []agent.ImageAttachment `json:"-"`
	// Files are uploaded bytes or workspace-local paths attached by callers.
	Files []FileAttachment `json:"-"`
	// ReasoningEffort controls the main model loop for this turn. The empty value
	// keeps the provider or model default.
	ReasoningEffort agent.ReasoningEffort `json:"reasoning_effort,omitempty"`
	// Mode selects the session capability profile. Empty defaults to run mode.
	Mode ChatMode `json:"mode,omitempty"`
	// Agent selects the responder for a single chat turn without modifying its text.
	// An empty selection follows the session route; "bqagent" uses the built-in model.
	Agent                extagent.AgentName `json:"agent,omitempty"`
	AgentModel           string             `json:"agent_model,omitempty"`
	AgentEffort          string             `json:"agent_effort,omitempty"`
	AgentInteractionMode string             `json:"agent_interaction_mode,omitempty"`
	AgentServiceTier     string             `json:"agent_service_tier,omitempty"`
	// ConversationType selects ordinary one-to-one chat or a coordinated group.
	// It is only authoritative when creating a new session.
	ConversationType ConversationType `json:"conversation_type,omitempty"`
}

// Attachment placeholders keep session bookkeeping and memory readable for
// turns that have no text. The model still receives the actual attachments.
const (
	imageOnlyPlaceholder = "[图片]"
	fileOnlyPlaceholder  = "[文件附件]"
	mixedOnlyPlaceholder = "[图片和文件附件]"
)

type GenerationMetrics struct {
	FirstTokenLatencyMS  int64         `json:"first_token_latency_ms"`
	PromptTokens         int           `json:"prompt_tokens,omitempty"`
	CachedPromptTokens   int           `json:"cached_prompt_tokens,omitempty"`
	CacheUsageAvailable  bool          `json:"cache_usage_available,omitempty"`
	CompletionTokens     int           `json:"completion_tokens,omitempty"`
	ReasoningTokens      int           `json:"reasoning_tokens,omitempty"`
	GenerationDurationMS int64         `json:"generation_duration_ms,omitempty"`
	TokensPerSecond      float64       `json:"tokens_per_second,omitempty"`
	CacheMetrics         *CacheMetrics `json:"cache_metrics,omitempty"`
}

type CacheMetrics struct {
	Available           bool    `json:"available"`
	Calls               int     `json:"calls"`
	InputTokens         int     `json:"input_tokens"`
	CacheReadTokens     int     `json:"cache_read_tokens"`
	CacheWriteTokens    int     `json:"cache_write_tokens"`
	UncachedInputTokens int     `json:"uncached_input_tokens"`
	HitRate             float64 `json:"hit_rate"`
}

type TurnResponse struct {
	Fork                      *forkAction        `json:"fork,omitempty"`
	Rewind                    *rewindAction      `json:"rewind,omitempty"`
	ActiveAgent               extagent.AgentName `json:"active_agent,omitempty"`
	ReplyAgent                extagent.AgentName `json:"reply_agent,omitempty"`
	ReplyAgentCommand         string             `json:"reply_agent_command,omitempty"`
	ReplyAgentModel           string             `json:"reply_agent_model,omitempty"`
	ReplyItemID               string             `json:"reply_item_id,omitempty"`
	ReplyAgentEffort          string             `json:"reply_agent_effort,omitempty"`
	ReplyAgentInteractionMode string             `json:"reply_agent_interaction_mode,omitempty"`
	ReplyAgentServiceTier     string             `json:"reply_agent_service_tier,omitempty"`
	ReplyAgentPreferredTier   string             `json:"reply_agent_preferred_tier,omitempty"`
	APIType                   agent.APIType      `json:"api_type,omitempty"`
	TurnID                    string             `json:"turn_id"`
	Outcome                   turn.Outcome       `json:"outcome"`
	SessionID                 string             `json:"session_id"`
	Reply                     string             `json:"reply"`
	ReplyKind                 string             `json:"reply_kind,omitempty"`
	RunID                     string             `json:"run_id,omitempty"`
	Model                     string             `json:"model,omitempty"`
	Mode                      ChatMode           `json:"mode"`
	ConversationType          ConversationType   `json:"conversation_type"`
	Generation                *GenerationMetrics `json:"generation,omitempty"`
	Streamed                  bool               `json:"-"`
	// PendingInputs are accepted mid-turn inputs the agent never consumed, so
	// callers can restore them as drafts.
	PendingInputs []turn.Input `json:"pending_inputs,omitempty"`
}

func generationMetricsFromAgent(metrics agent.TurnGenerationMetrics) *GenerationMetrics {
	if (!metrics.Available || metrics.FirstTokenLatency < 0) && metrics.CacheMetrics.Calls == 0 {
		return nil
	}
	generation := &GenerationMetrics{}
	if metrics.Available && metrics.FirstTokenLatency >= 0 {
		firstTokenLatencyMS := metrics.FirstTokenLatency.Milliseconds()
		if firstTokenLatencyMS == 0 {
			firstTokenLatencyMS = 1
		}
		generation.FirstTokenLatencyMS = firstTokenLatencyMS
		generation.PromptTokens = metrics.PromptTokens
		generation.CachedPromptTokens = metrics.CachedPromptTokens
		generation.CacheUsageAvailable = metrics.CacheUsageAvailable
		generation.CompletionTokens = metrics.CompletionTokens
		generation.ReasoningTokens = metrics.ReasoningTokens
	}
	// The rate may come from an earlier call when the final one has no
	// reliable sample, so it does not depend on final-call availability.
	if speed := metrics.TokensPerSecond; speed > 0 && !math.IsInf(speed, 0) {
		generation.TokensPerSecond = speed
	}
	if metrics.GenerationDuration > 0 {
		generation.GenerationDurationMS = metrics.GenerationDuration.Milliseconds()
		if generation.GenerationDurationMS == 0 {
			generation.GenerationDurationMS = 1
		}
	}
	if metrics.CacheMetrics.Calls > 0 {
		generation.CacheMetrics = &CacheMetrics{
			Available:           metrics.CacheMetrics.Available,
			Calls:               metrics.CacheMetrics.Calls,
			InputTokens:         metrics.CacheMetrics.InputTokens,
			CacheReadTokens:     metrics.CacheMetrics.CacheReadTokens,
			CacheWriteTokens:    metrics.CacheMetrics.CacheWriteTokens,
			UncachedInputTokens: metrics.CacheMetrics.UncachedInputTokens,
			HitRate:             metrics.CacheMetrics.HitRate,
		}
	}
	return generation
}

// Invocation controls session creation and presentation. Permissions and
// execution are always resolved from the request and locked session.
type Invocation uint8

const (
	Chat Invocation = iota
	Foreground
	Background
	Evaluation
)

type TurnOptions struct {
	Invocation  Invocation
	ErrorWriter io.Writer
	// SessionLogHeader replays diagnostics emitted before the foreground log was opened.
	SessionLogHeader string
	// RenderUsage writes a transport-specific summary immediately before the reply.
	RenderUsage func(io.Writer)
	// HistorySink observes restored text without exposing mutable history to the caller.
	HistorySink func(role, text string)
	// Set by the channel only when creating a session.
	createdVia  string
	InputTarget func(extagent.SessionState)
	// Inputs lets the caller (e.g. the TUI) own the turn input queue. When nil,
	// a queue from the context is reused, otherwise a new one is created.
	Inputs      *turn.InputQueue
	MessageSink turn.Sink
	// SessionSink observes the canonical session before model work starts.
	// Callers must keep it nonblocking.
	SessionSink         func(string)
	OutputWriter        io.Writer
	ProgressWriter      io.Writer
	TokenSink           io.Writer
	ToolEventSink       agent.ToolEventSink
	GroupEventSink      GroupEventSink
	ACPPermissionSink   extagent.ACPPermissionSink
	ExternalTextSink    func(ExternalTextEvent)
	ExternalPlanSink    func(ExternalPlanEvent)
	ExternalSummarySink func(ExternalSummaryEvent)
	ExternalContextSink func(extagent.AgentName, extagent.ContextUsage)
	ExternalCommandSink func(extagent.AgentName, string)
	Stream              bool
	MaxIterations       int
	Stage               agent.StageConfig
}
