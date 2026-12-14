package server

import (
	"context"
	"fmt"
	"strings"

	"bqagent/internal/extagent"
	"bqagent/internal/turn"
)

func (service *ConversationService) HandleTurnWithOptions(ctx context.Context, request TurnRequest, options TurnOptions) (response TurnResponse, err error) {
	service = service.withLLMSnapshot()
	// Failures before the session log opens still belong on the CLI error stream.
	if options.Invocation.single() {
		defer func() {
			if err != nil {
				writeTurnError(options.ErrorWriter, err)
			}
		}()
	}
	defer func() { response.APIType = service.apiType }()
	turnID := strings.TrimSpace(request.TurnID)
	if turnID == "" {
		turnID = turn.NewID()
	}
	if !validTurnID(turnID) {
		return TurnResponse{}, fmt.Errorf("invalid turn_id")
	}
	if !request.TaskRelation.Valid() {
		return TurnResponse{}, fmt.Errorf("invalid task_relation")
	}
	defer func() {
		response.TurnID = turnID
		response.Outcome.Resolve(err)
	}()
	if err := ctx.Err(); err != nil {
		return TurnResponse{}, err
	}
	message := strings.TrimSpace(request.Message)
	if request.queuedMessage && (request.SessionID == "" || !validQueuedText(request.Agent, message, len(request.Images)+len(request.Files) > 0)) {
		return TurnResponse{}, fmt.Errorf("无效的排队文本或接收者")
	}
	if request.queuedCompact {
		name, text, explicit, parseErr := extagent.ParseRoute(message)
		if parseErr != nil || !explicit || name != request.Agent || request.SessionID == "" ||
			(name != extagent.AgentCodex && name != extagent.AgentPi && name != extagent.AgentClaude) || extagent.ParseCompactCommand(text, false) == nil {
			return TurnResponse{}, fmt.Errorf("无效的排队压缩命令")
		}
	}
	// A stop request must reach the active process while its turn holds the lease.
	if isStopCommand(message) {
		mode := ChatModeRun
		conversationType := ConversationTypeDefault
		if strings.TrimSpace(string(request.Mode)) != "" {
			var modeErr error
			mode, modeErr = parseChatMode(string(request.Mode))
			if modeErr != nil {
				return TurnResponse{}, modeErr
			}
		} else if sessionID := strings.TrimSpace(request.SessionID); sessionID != "" {
			if savedSession, openErr := service.store.Open(sessionID); openErr == nil {
				mode = storedChatMode(savedSession.Meta().CurrentMode)
				conversationType = storedConversationType(savedSession.Meta().ConversationType)
			}
		}
		reply := service.stopProcessGroupReply(request.PeerKey, request.SessionID)
		if options.Invocation.single() {
			writeTurnReply(options.OutputWriter, reply, false)
		}
		active, _ := service.externalBroker.ActiveAgent(strings.TrimSpace(request.SessionID))
		return TurnResponse{SessionID: strings.TrimSpace(request.SessionID), Reply: reply, Mode: mode, ConversationType: conversationType, ActiveAgent: active}, nil
	}
	if message == "" && len(request.Images) == 0 && len(request.Files) == 0 {
		return TurnResponse{}, fmt.Errorf("message or attachments are required")
	}
	if _, isModeCommand := chatModeCommand(message); isModeCommand && (len(request.Images) > 0 || len(request.Files) > 0) {
		return TurnResponse{}, fmt.Errorf("模式切换命令不能携带图片或文件附件")
	}

	request.TurnID = turnID
	inputs := options.Inputs
	if inputs == nil {
		inputs = turn.Inputs(ctx)
	}
	if inputs == nil {
		inputs = &turn.InputQueue{}
	}
	turnCtx, cancel := context.WithCancel(turn.WithInputQueue(ctx, inputs))
	unregister, registered := service.activeTurns.RegisterWithInputs(turnID, cancel, inputs)
	if !registered {
		cancel()
		return TurnResponse{}, fmt.Errorf("turn %q is already active", turnID)
	}
	defer func() {
		response.PendingInputs = inputs.Close()
		unregister()
		cancel()
	}()

	executor := TurnExecutor{service: service, request: request, options: options, inputs: inputs, message: message}
	return executor.Execute(turnCtx)
}
