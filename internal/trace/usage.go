package trace

import (
	"time"
)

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
