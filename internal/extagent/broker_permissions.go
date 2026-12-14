package extagent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
)

type pendingPermission struct {
	ctx      context.Context
	request  ACPPermissionRequest
	response chan acpPermissionOutcome
	taken    bool
	receipt  *permissionReceipt
}

// All claims, including cancellation during session cleanup, run under the
// broker lock. A submitted native decision still blocks until its wire receipt.
func (p *pendingPermission) resolve(outcome acpPermissionOutcome) {
	if !p.taken {
		p.taken = true
		p.response <- outcome
	}
}

func (p *pendingPermission) cancel() {
	if p.receipt != nil {
		p.receipt.revoked.Store(true)
	}
	p.resolve(acpPermissionOutcome{Outcome: "cancelled"})
}

func (broker *ExternalAgentBroker) awaitPermission(ctx context.Context, bqSessionID string, agent AgentName, params acpPermissionParams, sink ACPPermissionSink, generation uint64) acpPermissionOutcome {
	if sink == nil || len(params.Options) == 0 {
		return acpPermissionOutcome{Outcome: "cancelled"}
	}
	broker.mu.Lock()
	if ctx.Err() != nil || broker.closed || broker.sessionGenerations[bqSessionID] != generation {
		broker.mu.Unlock()
		return acpPermissionOutcome{Outcome: "cancelled"}
	}
	requestID := "acp-permission-" + rand.Text()
	request := ACPPermissionRequest{
		RequestID: requestID, BQSessionID: bqSessionID, Agent: agent,
		ExternalSessionID: params.SessionID, ToolCall: append(json.RawMessage(nil), params.ToolCall...),
		Options: append([]ACPPermissionOption(nil), params.Options...), Dialog: params.Dialog,
	}
	pending := &pendingPermission{ctx: ctx, request: request, response: make(chan acpPermissionOutcome, 1), receipt: params.receipt}
	broker.pendingPermissions[requestID] = pending
	broker.mu.Unlock()

	sink.EmitACPPermissionRequest(request)
	if params.published != nil {
		params.published()
	}
	remove := func() bool {
		broker.mu.Lock()
		defer broker.mu.Unlock()
		if broker.pendingPermissions[requestID] != pending {
			return false
		}
		delete(broker.pendingPermissions, requestID)
		return true
	}
	select {
	case <-ctx.Done():
		remove()
		request.Expired = true
		emitPermissionResolution(sink, request)
		return acpPermissionOutcome{Outcome: "cancelled"}
	case outcome := <-pending.response:
		request.Selected, request.Expired = outcome.OptionID, outcome.Outcome != "selected"
		if request.Dialog != nil && request.Dialog.Method == "question" {
			if outcome.OptionID == "cancel" {
				request.Selected, request.Expired = "", true
			} else if request.Dialog.Secret && !request.Expired {
				// Only the originating RPC receives the user's answer.
				request.Selected = "answered"
			}
		}
		if params.receipt == nil {
			remove()
			emitPermissionResolution(sink, request)
		} else {
			params.receipt.publish = func(delivered bool) {
				if !remove() || !delivered {
					request.Selected, request.Expired = "", true
				} else if request.Selected == "submit" && len(outcome.Answers) != 0 {
					request.Dialog = answeredDialog(request.Dialog, outcome.Answers)
				}
				emitPermissionResolution(sink, request)
			}
		}
		return outcome
	}
}

// Interactive clients subscribe to the outcome as well as the original
// prompt so a reconnect never resurrects a resolved permission request.
func emitPermissionResolution(sink ACPPermissionSink, request ACPPermissionRequest) {
	if observer, ok := sink.(interface{ EmitACPPermissionResolution(ACPPermissionRequest) }); ok {
		observer.EmitACPPermissionResolution(request)
	} else if request.Dialog != nil && request.Expired {
		sink.EmitACPPermissionRequest(request)
	}
}

func (broker *ExternalAgentBroker) RespondPermission(requestID, optionID string) error {
	return broker.RespondPrompt(requestID, optionID, nil)
}

func (broker *ExternalAgentBroker) RespondPrompt(requestID, optionID string, value *string) error {
	return broker.RespondPromptWithAnswers(requestID, optionID, value, nil)
}

func (broker *ExternalAgentBroker) RespondPromptWithAnswers(requestID, optionID string, value *string, answers []QuestionAnswer) error {
	if broker == nil {
		return ErrPermissionNotFound
	}
	requestID = strings.TrimSpace(requestID)
	optionID = strings.TrimSpace(optionID)
	broker.mu.Lock()
	defer broker.mu.Unlock()
	pending := broker.pendingPermissions[requestID]
	if pending == nil || pending.taken || pending.ctx.Err() != nil {
		return ErrPermissionNotFound
	}
	valid := false
	for _, option := range pending.request.Options {
		if option.OptionID == optionID {
			valid = true
			break
		}
	}
	if !valid {
		return fmt.Errorf("permission option %q was not offered", optionID)
	}
	dialog := pending.request.Dialog
	if dialog != nil && len(dialog.Questions) != 0 && optionID == "submit" {
		var err error
		answers, err = orderedQuestionAnswers(dialog.Questions, answers)
		if err != nil {
			return err
		}
	} else if answers != nil {
		return fmt.Errorf("此选项不接受分组回答")
	}
	textAnswer := dialog != nil && (dialog.Method == "input" || dialog.Method == "editor" || dialog.Method == "question" && dialog.FreeText) && optionID == "submit"
	if textAnswer != (value != nil) {
		return fmt.Errorf("invalid text answer for option %q", optionID)
	}
	if dialog != nil && dialog.Method == "question" && value != nil && (strings.TrimSpace(*value) == "" || len(*value) > 64<<10) {
		return fmt.Errorf("请填写有效的回答")
	}
	if pending.receipt == nil {
		delete(broker.pendingPermissions, requestID)
	}
	pending.resolve(acpPermissionOutcome{Outcome: "selected", OptionID: optionID, Value: value, Answers: answers})
	return nil
}

// HasPendingPrompt reports a live prompt that blocks native input in this chat.
func (broker *ExternalAgentBroker) HasPendingPrompt(id string) bool {
	if broker == nil {
		return false
	}
	broker.mu.Lock()
	for _, p := range broker.pendingPermissions {
		if p.request.BQSessionID == id && p.ctx.Err() == nil && (p.request.Dialog == nil || !p.request.Dialog.NonBlocking) {
			broker.mu.Unlock()
			return true
		}
	}
	client, _ := broker.acpClients[acpClientKey{sessionID: id, agent: AgentCodex}].(*codexAppServerClient)
	broker.mu.Unlock()
	return client != nil && client.blockingPrompt()
}
