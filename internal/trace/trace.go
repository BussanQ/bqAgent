package trace

import (
	"context"
	"strings"
	"time"

	"bqagent/internal/turn"
)

type contextKey string

const runIDContextKey contextKey = "bqagent-run-id"

func WithRunID(ctx context.Context, runID string) context.Context {
	return context.WithValue(ctx, runIDContextKey, strings.TrimSpace(runID))
}
func RunIDFromContext(ctx context.Context) string {
	value, _ := ctx.Value(runIDContextKey).(string)
	return value
}

type Status string

const (
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
)

type TokenUsage struct {
	PromptTokens           int  `json:"prompt_tokens,omitempty"`
	CachedPromptTokens     int  `json:"cached_prompt_tokens,omitempty"`
	CacheWritePromptTokens int  `json:"cache_write_prompt_tokens,omitempty"`
	CompletionTokens       int  `json:"completion_tokens,omitempty"`
	TotalTokens            int  `json:"total_tokens,omitempty"`
	Estimated              bool `json:"estimated,omitempty"`
}

type ErrorInfo struct {
	Category string `json:"category"`
	Message  string `json:"message"`
}

type ModelRecovery struct {
	Kind       string
	Attempt    int
	Category   string
	StatusCode int
	DelayMS    int64
}

type ModelCallMetadata struct {
	Purpose, Model           string
	RetryCount               int
	ReasoningDowngraded      bool
	ReasoningDowngradeSource string
	StablePromptHash         string
	ToolSetHash              string
	CacheMode                string
	CacheDowngradeReason     string
	Recoveries               []ModelRecovery
}

type Artifact struct {
	Path   string `json:"path"`
	Kind   string `json:"kind,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

type VerifierResult struct {
	Name    string `json:"name"`
	Passed  bool   `json:"passed"`
	Message string `json:"message,omitempty"`
}

type ModelUsage struct {
	Usage          TokenUsage `json:"usage"`
	Calls          int        `json:"calls"`
	RetryCount     int        `json:"retry_count"`
	DurationMS     int64      `json:"duration_ms"`
	EstimatedCalls int        `json:"estimated_calls"`
}

func (u *TokenUsage) add(v TokenUsage) {
	u.PromptTokens += v.PromptTokens
	u.CachedPromptTokens += v.CachedPromptTokens
	u.CacheWritePromptTokens += v.CacheWritePromptTokens
	u.CompletionTokens += v.CompletionTokens
	u.TotalTokens += v.TotalTokens
	u.Estimated = u.Estimated || v.Estimated
}

type RunTrace struct {
	ByPurpose            map[string]ModelUsage `json:"usage_by_purpose,omitempty"`
	Outcome              *turn.Outcome         `json:"outcome,omitempty"`
	SchemaVersion        int                   `json:"schema_version"`
	RunID                string                `json:"run_id"`
	ParentRunID          string                `json:"parent_run_id,omitempty"`
	SessionID            string                `json:"session_id"`
	TurnID               string                `json:"turn_id"`
	Kind                 string                `json:"kind"`
	Status               Status                `json:"status"`
	Model                string                `json:"model,omitempty"`
	PromptVersion        string                `json:"prompt_version,omitempty"`
	StablePromptHash     string                `json:"stable_prompt_hash,omitempty"`
	ToolSetHash          string                `json:"tool_set_hash,omitempty"`
	CacheMode            string                `json:"cache_mode,omitempty"`
	CacheDowngradeReason string                `json:"cache_downgrade_reason,omitempty"`
	ContextVersion       string                `json:"context_version,omitempty"`
	Usage                TokenUsage            `json:"usage,omitempty"`
	RetryCount           int                   `json:"retry_count,omitempty"`
	Error                *ErrorInfo            `json:"error,omitempty"`
	FinalSummary         string                `json:"final_summary,omitempty"`
	Artifacts            []Artifact            `json:"artifacts,omitempty"`
	Verifiers            []VerifierResult      `json:"verifiers,omitempty"`
	StartedAt            time.Time             `json:"started_at"`
	FinishedAt           *time.Time            `json:"finished_at,omitempty"`
}

type Event struct {
	Sequence int64          `json:"sequence"`
	Time     time.Time      `json:"time"`
	Type     string         `json:"type"`
	Data     map[string]any `json:"data,omitempty"`
}

type Feedback struct {
	RunID     string    `json:"run_id"`
	Rating    string    `json:"rating"`
	Comment   string    `json:"comment,omitempty"`
	Source    string    `json:"source,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}
