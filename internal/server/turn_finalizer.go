package server

import (
	"context"
	"errors"
	"fmt"

	"bqagent/internal/agent"
	"bqagent/internal/turn"
)

// TurnFinalizer is the sole owner of the terminal response, working history,
// session status, trace completion and final message event, under the lease.
type TurnFinalizer struct {
	service *ConversationService
	session *turnSession
	options TurnOptions
	turnID  string
	turnLog

	managed    *agent.TurnResult
	external   *externalReply
	command    bool
	control    string
	finalEvent *turn.Event
}

// Live snapshots continue to stream. A final answer must not reach consumers
// before its working context and outcome have been durably accepted.
func (f *TurnFinalizer) observe(event turn.Event) {
	if event.Kind == "message.completed" && event.Phase == "final_answer" {
		f.finalEvent = &event
		return
	}
	if sink := f.options.MessageSink; sink != nil {
		sink(event)
	}
}

func (f *TurnFinalizer) Finish(ctx context.Context, response *TurnResponse, runErr error) error {
	c := f.session
	response.SessionID = c.Session.ID()
	if runErr == nil && f.managed == nil {
		runErr = ctx.Err()
	}
	if ctx.Err() != nil && c.kind == ConversationTypeGroup && f.service.externalBroker != nil {
		runErr = errors.Join(runErr, f.service.externalBroker.ClearGroup(c.Session.ID()))
	}
	if c.kind != ConversationTypeGroup && runErr == nil {
		response.ActiveAgent, runErr = f.service.externalBroker.ActiveAgent(c.Session.ID())
	}
	if runErr != nil && f.control != "" {
		runErr = errors.Join(runErr, c.restoreSettings())
	}
	result := agent.TurnResult{Outcome: response.Outcome}
	switch {
	case f.managed != nil:
		result = *f.managed
	case f.external != nil:
		if err := f.external.record(response, runErr); err != nil {
			runErr = errors.Join(runErr, err)
		} else {
			result.Messages = c.Messages
		}
	case f.command && runErr == nil:
		runErr = f.recordCommand(response.Reply)
		if runErr == nil {
			result.Messages = c.Messages
		}
	case runErr == nil: // Direct group replies already persisted participant messages.
		result.Messages = c.Messages
	}
	runErr = f.persist(&result, runErr)
	response.Outcome = result.Outcome
	response.RunID = f.runID
	response.Model = f.service.effectiveModel(c.Session)
	response.Mode = storedChatMode(c.Session.Meta().CurrentMode)
	response.ConversationType = storedConversationType(c.Session.Meta().ConversationType)
	if runErr != nil {
		response.Reply = ""
		response.Generation = nil
	} else if f.external != nil {
		f.external.checkpoint(c, response)
	}
	f.publish(response, runErr)
	return runErr
}

func (f *TurnFinalizer) persist(result *agent.TurnResult, err error) error {
	// The loop already enforces the budget. Re-pruning its output here would
	// discard investigation results and could resurrect an old summary.
	if f.managed == nil && len(result.Messages) > 0 {
		result.Messages = agent.BoundWorkingMessages(result.Messages, f.service.context)
	}
	return f.session.FinishTurn(result, err)
}

func (f *TurnFinalizer) recordCommand(reply string) error {
	c := f.session
	rows := []map[string]any{}
	if f.control != "" {
		rows = append(rows, map[string]any{"role": "user", "content": f.control})
	}
	rows = append(rows, map[string]any{"role": "assistant", "content": reply})
	if err := c.Session.RecordMessages(rows...); err != nil {
		if f.control != "" {
			return errors.Join(err, c.restoreSettings())
		}
		return err
	}
	c.Messages = append(c.Messages, rows...)
	return nil
}

func (c *turnSession) restoreSettings() error {
	saved, previous := c.Session, c.previous
	var err error
	if saved.Meta().CurrentModel != previous.CurrentModel {
		err = errors.Join(err, saved.SetCurrentModel(previous.CurrentModel))
	}
	if saved.Meta().FastMode != previous.FastMode {
		err = errors.Join(err, saved.SetFastMode(previous.FastMode))
	}
	if saved.Meta().CurrentMode != previous.CurrentMode {
		err = errors.Join(err, saved.SetCurrentMode(previous.CurrentMode))
	}
	return err
}

func (f *TurnFinalizer) publish(r *TurnResponse, err error) {
	if f.options.RenderUsage != nil && f.logWriter != nil {
		f.options.RenderUsage(f.logWriter)
	}
	if err != nil {
		writeTurnError(f.errorWriter, err)
	} else {
		writeTurnReply(f.logWriter, r.Reply, r.Streamed && !f.options.Invocation.single())
	}
	if f.recorder != nil {
		if finishErr := f.recorder.FinishTurn(r.Reply, err, r.Outcome); finishErr != nil {
			fmt.Fprintf(f.errorWriter, "trace finish failed: %v\n", finishErr)
		}
	}
	if err != nil || f.options.MessageSink == nil {
		return
	}
	if f.finalEvent != nil {
		f.options.MessageSink(*f.finalEvent)
	}
	if f.command && r.Reply != "" {
		f.options.MessageSink(turn.Event{TurnID: f.turnID, ItemID: f.turnID + "/message-1", Seq: 1, Kind: "message.completed", Phase: "final_answer", Text: r.Reply})
	}
}
