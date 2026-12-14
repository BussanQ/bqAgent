package server

import (
	"context"
	"fmt"
	"strings"
)

func isControlCommand(message string) bool {
	if _, ok := chatModeCommand(message); ok {
		return true
	}
	command, _ := splitFirstToken(message)
	switch strings.ToLower(command) {
	case "/fast", "/feedback", "/model":
		return true
	}
	return false
}

func (e *TurnExecutor) controlCommand() (TurnResponse, error) {
	e.inputs.Close()
	if _, ok := chatModeCommand(e.message); ok {
		return e.commandReply(chatModeCommandReply(e.session.mode), nil)
	}
	saved := e.session.Session
	attachments := len(e.request.Images)+len(e.request.Files) > 0
	command, _ := splitFirstToken(e.message)
	var reply string
	var err error
	switch strings.ToLower(command) {
	case "/feedback":
		reply, _, err = e.service.handleFeedbackCommand(e.message, saved)
	case "/fast":
		reply, _, err = e.service.handleFastCommand(e.message, saved, attachments)
	case "/model":
		if attachments {
			return TurnResponse{}, fmt.Errorf("/model 命令不能携带图片或文件附件")
		}
		reply, _, err = e.service.handleModelCommand(e.message, saved)
	}
	return e.commandReply(reply, err)
}

func (e *TurnExecutor) shortcut(ctx context.Context) (string, bool, error) {
	if e.session.kind == ConversationTypeGroup && isExternalRouteCommand(e.message) {
		return "群聊会话请使用 @成员名 进行交互，例如 @codex 或 @opencode。", true, nil
	}
	if e.session.mode == ChatModeAsk && askModeBlockedCommand(e.message) {
		return askModeBlockedCommandReply(), true, nil
	}
	if reply, handled, err := e.service.handleMemoryCommand(e.message, e.final.runID); handled {
		return reply, true, err
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	return e.service.handleAgentCommand(ctx, e.message, e.session.Session.ID(), e.final.recorder)
}

func (e *TurnExecutor) commandReply(reply string, err error) (TurnResponse, error) {
	if err != nil {
		return TurnResponse{}, err
	}
	e.final.command = true
	return TurnResponse{Reply: reply}, nil
}
