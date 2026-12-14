package runtime

import (
	"errors"

	"bqagent/internal/agent"
	"bqagent/internal/turn"
)

// FinishTurn keeps the exact managed history even on failure. A second round
// of pruning here can lose investigation results or revive a stale summary.
func (c *Conversation) FinishTurn(result *agent.TurnResult, runErr error) error {
	if len(result.Messages) > 0 {
		c.Messages = result.Messages
		if err := c.SaveWorkingContext(); err != nil {
			runErr = errors.Join(runErr, err)
		}
	}
	result.Outcome.Resolve(runErr)
	if c.Session != nil {
		if err := c.Session.MarkTurnEnded(result.Outcome); err != nil {
			runErr = errors.Join(runErr, err)
			result.Outcome.Set(turn.Failed, runErr.Error())
		}
	}
	return runErr
}
