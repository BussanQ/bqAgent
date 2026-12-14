package session

import (
	"encoding/json"
	"os"
	"strings"
	"time"

	"bqagent/internal/atomicfile"
	"bqagent/internal/privatefile"
)

type ContextCheckpoint struct {
	Summary                string           `json:"summary"`
	TailMessages           []map[string]any `json:"tail_messages"`
	SystemPrompt           string           `json:"system_prompt,omitempty"`
	PromptStableHash       string           `json:"prompt_stable_hash,omitempty"`
	PromptMessageCount     int              `json:"prompt_message_count,omitempty"`
	SourceTranscriptSHA256 string           `json:"source_transcript_sha256,omitempty"`
	SourceTranscriptSize   int64            `json:"source_transcript_size,omitempty"`
	UpdatedAt              time.Time        `json:"updated_at"`
}

// TranscriptProvenance identifies the exact raw messages.jsonl content used to
// build a context checkpoint. ModTime is retained only for legacy checkpoints
// that predate the content-based fields.
type TranscriptProvenance struct {
	SHA256  string
	Size    int64
	ModTime time.Time
}

func (session *Session) SaveCheckpoint(checkpoint ContextCheckpoint) error {
	if err := privatefile.MkdirAll(session.Dir()); err != nil {
		return err
	}
	content, err := json.MarshalIndent(checkpoint, "", "  ")
	if err != nil {
		return err
	}
	content = append(content, '\n')
	return atomicfile.Write(session.CheckpointPath(), content, privatefile.FileMode)
}

func (session *Session) LoadCheckpoint() (ContextCheckpoint, error) {
	content, err := os.ReadFile(session.CheckpointPath())
	if err != nil {
		return ContextCheckpoint{}, err
	}
	var checkpoint ContextCheckpoint
	if err := json.Unmarshal(content, &checkpoint); err != nil {
		return ContextCheckpoint{}, err
	}
	return checkpoint, nil
}

func (session *Session) SaveCheckpointSummary(summary string, tailMessages []map[string]any, systemPrompt string) error {
	return session.SaveCheckpointSummaryWithPrompt(summary, tailMessages, systemPrompt, "", 1)
}

func (session *Session) SaveCheckpointSummaryWithPrompt(summary string, tailMessages []map[string]any, systemPrompt, stableHash string, promptMessageCount int) error {
	provenance, err := session.LoadTranscriptProvenance()
	if err != nil {
		return err
	}

	clonedTail := make([]map[string]any, len(tailMessages))
	for i, message := range tailMessages {
		copyMessage := make(map[string]any, len(message))
		for key, value := range message {
			copyMessage[key] = value
		}
		clonedTail[i] = copyMessage
	}
	checkpoint := ContextCheckpoint{
		Summary:                strings.TrimSpace(summary),
		TailMessages:           clonedTail,
		SystemPrompt:           systemPrompt,
		PromptStableHash:       strings.TrimSpace(stableHash),
		PromptMessageCount:     promptMessageCount,
		SourceTranscriptSHA256: provenance.SHA256,
		SourceTranscriptSize:   provenance.Size,
		UpdatedAt:              time.Now().UTC(),
	}
	return session.SaveCheckpoint(checkpoint)
}
