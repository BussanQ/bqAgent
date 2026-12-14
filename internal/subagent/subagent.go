package subagent

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"bqagent/internal/extagent"
	apptrace "bqagent/internal/trace"
)

type Status string

const (
	StatusQueued      Status = "queued"
	StatusRunning     Status = "running"
	StatusCompleted   Status = "completed"
	StatusFailed      Status = "failed"
	StatusInterrupted Status = "interrupted"
	StatusCanceled    Status = "canceled"

	maxGlobalSubagents  = 6
	leaseLockStaleAfter = 30 * time.Second
)

type Budget struct {
	Timeout    time.Duration `json:"-"`
	TimeoutSec int64         `json:"timeout_sec"`
	Retries    int           `json:"retries"`
	MaxLogSize int64         `json:"max_log_size"`
}

type Task struct {
	FinalTree          string              `json:"final_tree,omitempty"`
	BaseTree           string              `json:"base_tree,omitempty"`
	PatchStatus        string              `json:"patch_status,omitempty"`
	ChangedFiles       []string            `json:"changed_files,omitempty"`
	AppliedAt          *time.Time          `json:"applied_at,omitempty"`
	ExecutionSucceeded bool                `json:"execution_succeeded,omitempty"`
	ID                 string              `json:"id"`
	ParentSessionID    string              `json:"parent_session_id"`
	ParentTurnID       string              `json:"parent_turn_id,omitempty"`
	ParentRunID        string              `json:"parent_run_id,omitempty"`
	RunID              string              `json:"run_id,omitempty"`
	ExecutionID        string              `json:"execution_id,omitempty"`
	LeaseID            string              `json:"lease_id,omitempty"`
	Agent              extagent.AgentName  `json:"agent"`
	Prompt             string              `json:"prompt"`
	FollowUps          []string            `json:"follow_ups,omitempty"`
	Status             Status              `json:"status"`
	Attempt            int                 `json:"attempt"`
	Budget             Budget              `json:"budget"`
	IncludeDirty       bool                `json:"include_dirty,omitempty"`
	BaseCommit         string              `json:"base_commit,omitempty"`
	HeadCommit         string              `json:"head_commit,omitempty"`
	WorktreePath       string              `json:"worktree_path,omitempty"`
	ExternalSessionID  string              `json:"external_session_id,omitempty"`
	PID                int                 `json:"pid,omitempty"`
	Result             string              `json:"result,omitempty"`
	Error              string              `json:"error,omitempty"`
	DegradedResume     bool                `json:"degraded_resume,omitempty"`
	CreatedAt          time.Time           `json:"created_at"`
	StartedAt          *time.Time          `json:"started_at,omitempty"`
	FinishedAt         *time.Time          `json:"finished_at,omitempty"`
	HeartbeatAt        *time.Time          `json:"heartbeat_at,omitempty"`
	Artifacts          []apptrace.Artifact `json:"artifacts,omitempty"`
}

type SpawnOptions struct {
	ParentSessionID string
	ParentTurnID    string
	ParentRunID     string
	Agent           extagent.AgentName
	Prompt          string
	Timeout         time.Duration
	Retries         int
	IncludeDirty    bool
}

func terminal(status Status) bool {
	return status == StatusCompleted || status == StatusFailed || status == StatusCanceled
}
func transient(err error) bool {
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "rate") || strings.Contains(text, "tempor") || strings.Contains(text, "connection")
}

func newID() string          { return "agent_" + newToken() }
func newLeaseID() string     { return "lease_" + newToken() }
func newExecutionID() string { return "exec_" + newToken() }
func newToken() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("20060102T150405.000000000Z") + "_" + hex.EncodeToString(b)
}

func ParseDuration(value string, fallback time.Duration) (time.Duration, error) {
	if strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	return time.ParseDuration(value)
}
func ParseInt(value string, fallback int) (int, error) {
	if strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	return strconv.Atoi(value)
}
