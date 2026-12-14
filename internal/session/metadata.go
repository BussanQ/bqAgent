package session

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"bqagent/internal/atomicfile"
	"bqagent/internal/privatefile"
	"bqagent/internal/turn"
)

type Status string

const (
	StatusCreated   Status = "created"
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
)

const StorageVersion = 1

type Meta struct {
	StorageVersion      int            `json:"storage_version,omitempty"`
	TranscriptMode      TranscriptMode `json:"transcript_mode,omitempty"`
	CreatedVia          string         `json:"created_via,omitempty"`
	ForkedFrom          *ForkOrigin    `json:"forked_from,omitempty"`
	LastTurnOutcome     *turn.Outcome  `json:"last_turn_outcome,omitempty"`
	FastMode            bool           `json:"fast_mode,omitempty"`
	ID                  string         `json:"id"`
	WorkspaceRoot       string         `json:"workspace_root"`
	Task                string         `json:"task,omitempty"`
	Background          bool           `json:"background,omitempty"`
	Chat                bool           `json:"chat,omitempty"`
	Status              Status         `json:"status"`
	CreatedAt           time.Time      `json:"created_at"`
	UpdatedAt           time.Time      `json:"updated_at"`
	LastError           string         `json:"last_error,omitempty"`
	LastRunID           string         `json:"last_run_id,omitempty"`
	CurrentModel        string         `json:"current_model,omitempty"`
	CurrentMode         string         `json:"current_mode,omitempty"`
	ConversationType    string         `json:"conversation_type,omitempty"`
	PromptSchemaVersion int            `json:"prompt_schema_version,omitempty"`
	PromptStableHash    string         `json:"prompt_stable_hash,omitempty"`
	PromptMessageCount  int            `json:"prompt_message_count,omitempty"`
}

func (session *Session) MarkRunning() error {
	return session.updateStatus(StatusRunning, "")
}

// MarkTurnEnded preserves the distinction between success and a recoverable stop.
func (session *Session) MarkTurnEnded(outcome turn.Outcome) error {
	message := ""
	if outcome.Status == turn.Failed {
		message = outcome.Reason
	}
	session.meta.LastTurnOutcome = &outcome
	return session.updateStatus(Status(outcome.Status), message)
}

func (session *Session) MarkCompleted() error {
	return session.MarkTurnEnded(turn.Outcome{Status: turn.Completed})
}

func (session *Session) MarkFailed(err error) error {
	outcome := turn.Outcome{}
	if err == nil {
		outcome.Set(turn.Failed, "")
	} else {
		outcome.Resolve(err)
	}
	return session.MarkTurnEnded(outcome)
}

func (session *Session) SetLastRunID(runID string) error {
	session.meta.LastRunID = strings.TrimSpace(runID)
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) SetFastMode(enabled bool) error {
	previous := session.meta
	session.meta.FastMode = enabled
	session.meta.UpdatedAt = time.Now().UTC()
	if err := session.persistMeta(); err != nil {
		session.meta = previous
		return err
	}
	return nil
}

func (session *Session) SetCurrentModel(model string) error {
	session.meta.CurrentModel = strings.TrimSpace(model)
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) SetCurrentMode(mode string) error {
	session.meta.CurrentMode = strings.TrimSpace(mode)
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) SetConversationType(conversationType string) error {
	session.meta.ConversationType = strings.TrimSpace(conversationType)
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) SetPromptSnapshot(schemaVersion int, stableHash string, messageCount int) error {
	session.meta.PromptSchemaVersion = schemaVersion
	session.meta.PromptStableHash = strings.TrimSpace(stableHash)
	session.meta.PromptMessageCount = messageCount
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) updateStatus(status Status, lastError string) error {
	session.meta.Status = status
	session.meta.LastError = lastError
	session.meta.UpdatedAt = time.Now().UTC()
	return session.persistMeta()
}

func (session *Session) persistMeta() error {
	if err := privatefile.MkdirAll(session.Dir()); err != nil {
		return err
	}

	content, err := json.MarshalIndent(session.meta, "", "  ")
	if err != nil {
		return err
	}
	content = append(content, '\n')
	return atomicfile.Write(filepath.Join(session.Dir(), "meta.json"), content, privatefile.FileMode)
}
