package agent

import (
	"context"

	"bqagent/internal/transcript"
)

// Only durable recorders need rejected candidates. Never pass reviewer text
// into a transcript, including when the reviewer is interrupted.
type candidateRecorder interface {
	RecordCandidate(map[string]any) error
}

func (a *Agent) auditCandidate(s *runState, itemID, disposition string, message map[string]any) error {
	if recorder, ok := a.recorder.(candidateRecorder); ok && s != nil {
		return recorder.RecordCandidate(map[string]any{
			"role": transcript.CandidateRole, "turn_id": s.id, "item_id": itemID,
			"disposition": disposition, "draft": message,
		})
	}
	return nil
}

func (a *Agent) recordFinal(s *runState, itemID, replaces string, message map[string]any) error {
	if s != nil {
		if replaces == "" {
			replaces = s.rejectedItem
		}
		s.rejectedItem = ""
		if _, ok := a.recorder.(candidateRecorder); ok {
			message[transcript.DeliveryKey] = map[string]any{"turn_id": s.id, "item_id": itemID, "replaces": replaces}
		}
	}
	return a.recordMessages(message)
}

// A local stop or stage summary is also a visible final response.
func (a *Agent) finishWithText(ctx context.Context, messages []map[string]any, reply string) (string, []map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return "", messages, err
	}
	state := turnRun(ctx)
	itemID := state.newItem()
	if state != nil {
		state.finalItem = itemID
	}
	final := map[string]any{"role": "assistant", "content": reply}
	if err := a.recordFinal(state, itemID, "", final); err != nil {
		return "", messages, err
	}
	return reply, append(messages, final), nil
}
