package server

import (
	"fmt"
	"log"
	"strings"

	"bqagent/internal/extagent"
	"bqagent/internal/session"
	"bqagent/internal/turn"
)

// StopTurn cancels the model request and every context-aware tool running for
// the identified turn. Channels can opt in by assigning TurnRequest.TurnID.
func (service *Service) StopTurn(turnID string) bool {
	if service == nil || service.activeTurns == nil {
		return false
	}
	if reg := service.webTurns; reg != nil {
		reg.queueMu.Lock()
		defer reg.queueMu.Unlock()
		if j := reg.get(turnID); j != nil && !j.ended() {
			j.stopRequested = true
			j.queueResumed = false
			if err := reg.pauseQueueForStop(service, j); err != nil {
				log.Printf("pause WebUI command queue: %v", err)
				_ = j.publish("queue_error", map[string]string{"error": "无法保存队列暂停状态：" + err.Error()})
			}
			service.activeTurns.Stop(turnID)
			j.cancel()
			return true
		}
	}
	return service.activeTurns.Stop(turnID)
}

// AddTurnInput queues steering or follow-up text for an active turn. It does
// not wait for the session lock held by the running turn.
func (service *Service) AddTurnInput(turnID string, kind turn.InputKind, text string) (turn.Input, error) {
	if service == nil || service.activeTurns == nil {
		return turn.Input{}, ErrTurnNotFound
	}
	if kind != turn.Steering && kind != turn.FollowUp {
		return turn.Input{}, fmt.Errorf("invalid input kind")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return turn.Input{}, fmt.Errorf("input text is required")
	}
	if _, _, clear := clearRoute(text, ""); clear && service.webTurns != nil && service.webTurns.get(turnID) != nil {
		return turn.Input{}, session.ErrContextBusy
	}
	input := turn.Input{ID: turn.NewID(), Kind: kind, Text: text}
	if err := service.activeTurns.AddInput(turnID, input); err != nil {
		return turn.Input{}, err
	}
	if service.webTurns != nil {
		if job := service.webTurns.get(turnID); job != nil {
			_ = job.publish("input_queued", input)
		}
	}
	return input, nil
}

func (service *Service) RespondACPPermission(requestID, optionID string) error {
	if service == nil || service.externalBroker == nil {
		return extagent.ErrPermissionNotFound
	}
	return service.externalBroker.RespondPermission(requestID, optionID)
}

func (service *Service) stopProcessGroupReply(peerKey string, sessionID string) string {
	if service.stopProcessGroup(peerKey, sessionID) > 0 {
		return stopCommandStoppedReply
	}
	return stopCommandIdleReply
}

func (service *Service) stopProcessGroup(peerKey string, sessionID string) int {
	if service == nil || service.processGroupStops == nil {
		return 0
	}
	return service.processGroupStops.Stop(stopKeys(peerKey, sessionID))
}
