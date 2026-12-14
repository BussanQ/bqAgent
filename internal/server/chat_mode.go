package server

import (
	"fmt"
	"strings"

	"bqagent/internal/extagent"
)

type ChatMode string

const (
	ChatModeRun ChatMode = "run"
	ChatModeAsk ChatMode = "ask"
)

func parseChatMode(value string) (ChatMode, error) {
	switch ChatMode(strings.ToLower(strings.TrimSpace(value))) {
	case "", ChatModeRun, "agent":
		return ChatModeRun, nil
	case ChatModeAsk:
		return ChatModeAsk, nil
	default:
		return "", fmt.Errorf("mode must be run or ask")
	}
}

func storedChatMode(value string) ChatMode {
	mode, err := parseChatMode(value)
	if err != nil {
		return ChatModeRun
	}
	return mode
}

func persistedChatMode(mode ChatMode) string {
	if mode == ChatModeAsk {
		return string(mode)
	}
	return ""
}

func chatModeCommand(message string) (ChatMode, bool) {
	command, _ := splitFirstToken(message)
	switch strings.ToLower(command) {
	case "/ask":
		return ChatModeAsk, true
	case "/run":
		return ChatModeRun, true
	default:
		return "", false
	}
}

func chatModeCommandReply(mode ChatMode) string {
	if mode == ChatModeAsk {
		return "已切换到 Ask 模式：只读问答，不会修改文件或执行命令。"
	}
	return "已切换到 Run 模式：已恢复完整工具能力。"
}

func askModeBlockedCommand(message string) bool {
	if extagent.IsRouteCommand(message) {
		return true
	}
	command, rest := splitFirstToken(message)
	switch strings.ToLower(command) {
	case "/agent":
		return true
	case "/memory":
		action, _ := splitFirstToken(rest)
		return !strings.EqualFold(action, "list") && !strings.EqualFold(action, "search")
	default:
		return false
	}
}

func askModeBlockedCommandReply() string {
	return "当前是 Ask 模式，只能进行只读问答，不能修改文件、执行命令或启动外部 Agent。请先输入 /run 切换到 Run 模式。"
}
