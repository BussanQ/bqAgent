package trace

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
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

type Store struct {
	root string
}

func NewStore(workspaceRoot string) *Store {
	return &Store{root: filepath.Join(workspaceRoot, ".agent", "runs")}
}

func (s *Store) Create(sessionID, turnID, parentRunID, kind, model, prompt string) (*Recorder, error) {
	if strings.TrimSpace(sessionID) == "" {
		sessionID = NewID("session")
	}
	if strings.TrimSpace(turnID) == "" {
		turnID = NewID("turn")
	}
	meta := RunTrace{
		SchemaVersion: 1,
		RunID:         NewID("run"),
		ParentRunID:   strings.TrimSpace(parentRunID),
		SessionID:     sessionID,
		TurnID:        turnID,
		Kind:          firstNonEmpty(kind, "agent"),
		Status:        StatusRunning,
		Model:         model,
		PromptVersion: HashText(normalizeText(prompt)),
		StartedAt:     time.Now().UTC(),
	}
	recorder := &Recorder{store: s, meta: meta}
	if err := recorder.persistMeta(); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(recorder.dir(), "output.log"), nil, 0o644); err != nil {
		return nil, err
	}
	_ = recorder.Event("run_started", map[string]any{"kind": meta.Kind})
	return recorder, nil
}

func (s *Store) Load(runID string) (RunTrace, error) {
	var meta RunTrace
	content, err := os.ReadFile(filepath.Join(s.root, safeID(runID), "meta.json"))
	if err != nil {
		return meta, err
	}
	err = json.Unmarshal(content, &meta)
	return meta, err
}

func (s *Store) AddFeedback(runID, rating, comment, source string) (Feedback, error) {
	rating = strings.ToLower(strings.TrimSpace(rating))
	if rating != "up" && rating != "down" {
		return Feedback{}, fmt.Errorf("rating must be up or down")
	}
	if _, err := s.Load(runID); err != nil {
		return Feedback{}, err
	}
	feedback := Feedback{RunID: safeID(runID), Rating: rating, Comment: strings.TrimSpace(comment), Source: source, CreatedAt: time.Now().UTC()}
	if err := appendJSONL(filepath.Join(s.root, safeID(runID), "feedback.jsonl"), feedback); err != nil {
		return Feedback{}, err
	}
	return feedback, nil
}

type Recorder struct {
	store *Store
	mu    sync.Mutex
	seq   int64
	meta  RunTrace
}

func (r *Recorder) RunID() string  { return r.meta.RunID }
func (r *Recorder) TurnID() string { return r.meta.TurnID }
func (r *Recorder) OpenOutputFile() (*os.File, error) {
	return os.OpenFile(filepath.Join(r.dir(), "output.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
}

func (r *Recorder) Event(eventType string, data map[string]any) error {
	if r == nil || r.store == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	event := Event{Sequence: r.seq, Time: time.Now().UTC(), Type: eventType, Data: RedactMap(data)}
	return appendJSONL(filepath.Join(r.dir(), "events.jsonl"), event)
}

func (r *Recorder) ModelCall(contextHash string, usage TokenUsage, duration time.Duration, err error) {
	r.ModelCallWithMetadata(contextHash, usage, duration, err, ModelCallMetadata{})
}

func (r *Recorder) ModelCallWithMetadata(contextHash string, usage TokenUsage, duration time.Duration, err error, metadata ModelCallMetadata) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if metadata.Purpose == "" {
		metadata.Purpose = "main"
	}
	if metadata.Purpose == "main" {
		r.meta.ContextVersion = contextHash
	}
	r.meta.Usage.add(usage)
	if r.meta.ByPurpose == nil {
		r.meta.ByPurpose = make(map[string]ModelUsage)
	}
	stats := r.meta.ByPurpose[metadata.Purpose]
	stats.Usage.add(usage)
	stats.Calls++
	stats.RetryCount += metadata.RetryCount
	stats.DurationMS += duration.Milliseconds()
	if usage.Estimated {
		stats.EstimatedCalls++
	}
	r.meta.ByPurpose[metadata.Purpose] = stats
	r.meta.RetryCount += metadata.RetryCount
	if metadata.Purpose == "main" && metadata.StablePromptHash != "" {
		r.meta.StablePromptHash = metadata.StablePromptHash
	}
	if metadata.Purpose == "main" && metadata.ToolSetHash != "" {
		r.meta.ToolSetHash = metadata.ToolSetHash
	}
	if metadata.Purpose == "main" && metadata.CacheMode != "" {
		r.meta.CacheMode = metadata.CacheMode
	}
	if metadata.Purpose == "main" && metadata.CacheDowngradeReason != "" {
		r.meta.CacheDowngradeReason = metadata.CacheDowngradeReason
	}
	_ = r.persistMetaLocked()
	r.mu.Unlock()
	data := map[string]any{
		"purpose": metadata.Purpose, "model": metadata.Model, "context_version": contextHash,
		"usage":              usage,
		"duration_ms":        duration.Milliseconds(),
		"retry_count":        metadata.RetryCount,
		"stable_prompt_hash": metadata.StablePromptHash,
		"tool_set_hash":      metadata.ToolSetHash,
		"cache_mode":         metadata.CacheMode,
	}
	if metadata.CacheDowngradeReason != "" {
		data["cache_downgrade_reason"] = metadata.CacheDowngradeReason
	}
	if metadata.ReasoningDowngraded {
		data["reasoning_downgraded"] = true
		data["reasoning_downgrade_source"] = metadata.ReasoningDowngradeSource
	}
	if err != nil {
		if metadata.Purpose != "review" {
			data["error"] = err.Error()
		}
		data["error_category"] = ClassifyError(err)
	}
	_ = r.Event("model_call", data)
	for _, recovery := range metadata.Recoveries {
		eventData := map[string]any{
			"purpose":     metadata.Purpose,
			"attempt":     recovery.Attempt,
			"category":    recovery.Category,
			"status_code": recovery.StatusCode,
			"delay_ms":    recovery.DelayMS,
		}
		_ = r.Event(recovery.Kind, eventData)
	}
}

// ToolExecution separates a tool invocation from the command it observes.
type ToolExecution struct {
	CallStatus      string `json:"call_status,omitempty"`
	ExecutionStatus string `json:"execution_status,omitempty"`
	JobID           string `json:"job_id,omitempty"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	ResultDelivered *bool  `json:"result_delivered,omitempty"`
}

func (r *Recorder) ToolCall(name string, arguments map[string]any, result string, duration time.Duration, err error, execution ...ToolExecution) {
	data := map[string]any{
		"name":           name,
		"arguments":      arguments,
		"result_summary": Summarize(result, 4096),
		"result_size":    len(result),
		"result_sha256":  HashText(result),
		"duration_ms":    duration.Milliseconds(),
	}
	if err != nil {
		data["error"] = err.Error()
		data["error_category"] = ClassifyError(err)
	}
	if len(execution) > 0 {
		state := execution[0]
		data["call_status"] = state.CallStatus
		if state.JobID != "" {
			data["execution_status"] = state.ExecutionStatus
			data["job_id"] = state.JobID
			if state.ExitCode != nil {
				data["exit_code"] = *state.ExitCode
			}
			if state.ResultDelivered != nil {
				data["result_delivered"] = *state.ResultDelivered
			}
		}
	}
	_ = r.Event("tool_call", data)
}

func (r *Recorder) AddArtifact(path, kind string) {
	if r == nil || strings.TrimSpace(path) == "" {
		return
	}
	artifact := Artifact{Path: path, Kind: kind}
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		artifact.Size = info.Size()
		if content, readErr := os.ReadFile(path); readErr == nil {
			artifact.SHA256 = HashBytes(content)
		}
	}
	r.mu.Lock()
	r.meta.Artifacts = append(r.meta.Artifacts, artifact)
	_ = r.persistMetaLocked()
	_ = writeJSONAtomic(filepath.Join(r.dir(), "artifacts.json"), r.meta.Artifacts)
	r.mu.Unlock()
	_ = r.Event("artifact", map[string]any{"artifact": artifact})
}

func (r *Recorder) AddVerifier(result VerifierResult) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.meta.Verifiers = append(r.meta.Verifiers, result)
	_ = r.persistMetaLocked()
	r.mu.Unlock()
	_ = r.Event("verifier", map[string]any{"name": result.Name, "passed": result.Passed, "message": result.Message})
}

func (r *Recorder) Finish(result string, err error) error {
	return r.FinishTurn(result, err, turn.Outcome{})
}

func (r *Recorder) FinishTurn(result string, err error, outcome turn.Outcome) error {
	if r == nil {
		return nil
	}
	now := time.Now().UTC()
	r.mu.Lock()
	r.meta.FinishedAt = &now
	r.meta.FinalSummary = Summarize(result, 4096)
	if err != nil {
		outcome.Set(turn.Failed, err.Error())
		if errors.Is(err, context.Canceled) {
			outcome.Set(turn.Interrupted, err.Error())
		}
		r.meta.Error = &ErrorInfo{Category: ClassifyError(err), Message: Summarize(err.Error(), 2048)}
	} else if outcome.Status == "" {
		outcome.Set(turn.Completed, "")
	}
	r.meta.Status = Status(outcome.Status)
	r.meta.Outcome = &outcome
	persistErr := r.persistMetaLocked()
	r.mu.Unlock()
	data := map[string]any{"status": r.meta.Status}
	if err != nil {
		data["error"] = err.Error()
	}
	_ = r.Event("run_finished", data)
	return persistErr
}

func (r *Recorder) dir() string { return filepath.Join(r.store.root, r.meta.RunID) }

func (r *Recorder) persistMeta() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.persistMetaLocked()
}

func (r *Recorder) persistMetaLocked() error {
	return writeJSONAtomic(filepath.Join(r.dir(), "meta.json"), r.meta)
}

func HashText(value string) string { return HashBytes([]byte(value)) }

func HashBytes(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

func HashJSON(value any) string {
	content, _ := json.Marshal(value)
	return HashBytes(content)
}

func NewID(prefix string) string {
	random := make([]byte, 5)
	_, _ = rand.Read(random)
	return fmt.Sprintf("%s_%s_%s", prefix, time.Now().UTC().Format("20060102T150405.000000000Z"), hex.EncodeToString(random))
}

var sensitiveKey = regexp.MustCompile(`(?i)(token|password|passwd|secret|authorization|cookie|api[_-]?key|credential)`)

func RedactMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	output := make(map[string]any, len(input))
	for key, value := range input {
		if sensitiveKey.MatchString(key) {
			output[key] = "[REDACTED]"
			continue
		}
		output[key] = redactValue(value)
	}
	return output
}

func redactValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return RedactMap(typed)
	case []any:
		result := make([]any, len(typed))
		for i, item := range typed {
			result[i] = redactValue(item)
		}
		return result
	case string:
		return Summarize(typed, 16*1024)
	default:
		return value
	}
}

func Summarize(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 || len(value) <= limit {
		return value
	}
	half := limit / 2
	return value[:half] + "\n... [truncated] ...\n" + value[len(value)-(limit-half):]
}

func ClassifyError(err error) string {
	if err == nil {
		return ""
	}
	type categorizedError interface {
		ErrorCategory() string
	}
	var categorized categorizedError
	if errors.As(err, &categorized) && strings.TrimSpace(categorized.ErrorCategory()) != "" {
		return categorized.ErrorCategory()
	}
	text := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, os.ErrPermission), strings.Contains(text, "permission"):
		return "persistence"
	case strings.Contains(text, "deadline"), strings.Contains(text, "timeout"):
		return "timeout"
	case strings.Contains(text, "canceled"), strings.Contains(text, "cancelled"):
		return "canceled"
	case strings.Contains(text, "invalid json"), strings.Contains(text, "arguments"):
		return "tool_arguments"
	case strings.Contains(text, "unknown tool"):
		return "tool_unknown"
	case strings.Contains(text, "chat completions request"):
		return "model_transport"
	case strings.Contains(text, "response contained no choices"), strings.Contains(text, "decode"):
		return "model_protocol"
	case strings.Contains(text, "external agent"), strings.Contains(text, "acp"):
		return "external_agent"
	case strings.Contains(text, "verifier"):
		return "verifier"
	default:
		return "tool_execution"
	}
}

func writeJSONAtomic(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	content = append(content, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func appendJSONL(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = file.Write(append(content, '\n'))
	return err
}

func normalizeText(value string) string { return strings.Join(strings.Fields(value), " ") }
func safeID(value string) string        { return filepath.Base(strings.TrimSpace(value)) }
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
