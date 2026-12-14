package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"bqagent/internal/extagent"
	appruntime "bqagent/internal/runtime"
	"bqagent/internal/session"
)

// SessionManager holds the writer lease from the first metadata read through
// the last history, trace and status write. One manager is used per turn.
type SessionManager struct {
	service *ConversationService
	release func()
}

func (m *SessionManager) Close() {
	if m.release != nil {
		m.release()
		m.release = nil
	}
}

type turnSession struct {
	*appruntime.Conversation
	model string
	mode  ChatMode
	kind  ConversationType
	group session.GroupConfig

	previous     session.Meta
	buildContext appruntime.SessionContextBuilder
}

// Open resolves permissions against the reloaded metadata and acquires the
// right to settle a turn only after validation succeeds.
func (m *SessionManager) Open(ctx context.Context, request TurnRequest, options TurnOptions, message string) (*turnSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	kind, err := parseConversationType(string(request.ConversationType))
	if err != nil {
		return nil, err
	}
	saved, err := m.acquire(ctx, request, options.Invocation)
	if err != nil {
		return nil, err
	}
	c := &turnSession{model: m.service.effectiveModel(saved), mode: ChatModeRun, kind: kind}
	if saved != nil {
		c.previous = saved.Meta()
		c.mode = storedChatMode(c.previous.CurrentMode)
		c.kind = storedConversationType(c.previous.ConversationType)
		if strings.TrimSpace(string(request.ConversationType)) != "" && c.kind != kind {
			return nil, fmt.Errorf("conversation_type cannot be changed for an existing session")
		}
		if c.kind == ConversationTypeGroup {
			c.group, err = saved.LoadGroupConfig()
			if err != nil {
				return nil, fmt.Errorf("load group configuration: %w", err)
			}
		}
	}
	if err := c.resolveMode(request, message); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stable, initial, err := m.service.currentPromptSnapshot(c.model)
	if err != nil {
		return nil, err
	}
	stable = appruntime.PromptForMode(stable, c.mode == ChatModeAsk)
	if c.kind == ConversationTypeGroup {
		if len(c.group.Participants) == 0 {
			c.group = newGroupConfig(m.service.GroupParticipants())
		}
		stable = promptForGroup(stable, c.group)
	}
	text := request.sessionText(message)
	creating := saved == nil
	if creating {
		saved, m.release, err = appruntime.CreateSession(ctx, m.service.store, session.CreateOptions{
			CreatedVia: options.createdVia, Task: text, Chat: !options.Invocation.single(),
			Background: options.Invocation == Background, ConversationType: persistedConversationType(c.kind),
		}, m.service.locker)
		if err != nil {
			return nil, err
		}
		c.previous = saved.Meta()
	}
	if err := ctx.Err(); err != nil {
		if creating {
			m.Close()
			return nil, errors.Join(err, saved.DiscardUnstarted())
		}
		return nil, err
	}
	if err := saved.MarkRunning(); err != nil {
		return nil, err
	}
	c.Conversation = &appruntime.Conversation{Session: saved, Prompt: stable}
	c.buildContext = func() (string, error) { return m.service.currentSessionContext(text, initial) }
	return c, nil
}

func (m *SessionManager) acquire(ctx context.Context, request TurnRequest, invocation Invocation) (*session.Session, error) {
	id := strings.TrimSpace(request.SessionID)
	queued := request.queuedCompact || request.queuedMessage
	if id == "" && !queued {
		return nil, nil
	}
	saved, release, err := appruntime.AcquireSession(ctx, m.service.store, id, m.service.locker)
	if err != nil {
		// Only an ordinary chat may replace a missing session.
		if !queued && invocation == Chat && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	m.release = release
	if queued {
		meta := saved.Meta()
		if !meta.Chat || storedChatMode(meta.CurrentMode) != ChatModeRun || storedConversationType(meta.ConversationType) == ConversationTypeGroup {
			return nil, fmt.Errorf("排队内容需要原来的 Run 单聊会话")
		}
	}
	return saved, nil
}

func (c *turnSession) resolveMode(request TurnRequest, message string) error {
	mode, conversationType := c.mode, c.kind
	var err error
	if strings.TrimSpace(string(request.Mode)) != "" {
		mode, err = parseChatMode(string(request.Mode))
		if err != nil {
			return err
		}
	}
	if commandMode, isModeCommand := chatModeCommand(message); isModeCommand {
		mode = commandMode
	}
	if conversationType == ConversationTypeGroup && mode != ChatModeRun {
		return fmt.Errorf("群聊会话仅支持 Run 模式")
	}
	if request.Agent != "" {
		if conversationType == ConversationTypeGroup {
			return fmt.Errorf("群聊请使用 @成员名 选择 Agent")
		}
		if request.Agent != builtinChatAgent {
			if !slices.Contains(extagent.SupportedAgents(), request.Agent) {
				return fmt.Errorf("未知的单聊 Agent：%s", request.Agent)
			}
			if _, modeCommand := chatModeCommand(message); mode == ChatModeAsk && !modeCommand {
				return errors.New(askModeBlockedCommandReply())
			}
		}
	}

	c.mode = mode
	return nil
}

func (request TurnRequest) sessionText(message string) string {
	if message != "" {
		return message
	}
	switch {
	case len(request.Images) > 0 && len(request.Files) > 0:
		return mixedOnlyPlaceholder
	case len(request.Files) > 0:
		return fileOnlyPlaceholder
	default:
		return imageOnlyPlaceholder
	}
}

func (conversation *turnSession) configure(ctx context.Context, options TurnOptions) error {
	if err := conversation.Restore(ctx, conversation.buildContext); err != nil {
		return err
	}
	conversationType, groupConfig, mode := conversation.kind, conversation.group, conversation.mode
	if err := ctx.Err(); err != nil {
		return err
	}
	if conversationType == ConversationTypeGroup {
		if conversation.Session.Meta().ConversationType != persistedConversationType(conversationType) {
			if err := conversation.Session.SetConversationType(persistedConversationType(conversationType)); err != nil {
				return err
			}
		}
		if _, loadErr := conversation.Session.LoadGroupConfig(); errors.Is(loadErr, os.ErrNotExist) {
			if err := conversation.Session.SaveGroupConfig(groupConfig); err != nil {
				return err
			}
		} else if loadErr != nil {
			return loadErr
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if conversation.Session.Meta().CurrentMode != persistedChatMode(mode) {
		if err := conversation.Session.SetCurrentMode(persistedChatMode(mode)); err != nil {
			return err
		}
	}
	if options.SessionSink != nil {
		options.SessionSink(conversation.Session.ID())
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if options.HistorySink != nil {
		for _, msg := range conversation.Messages {
			role, _ := msg["role"].(string)
			text, _ := msg["content"].(string)
			options.HistorySink(role, text)
		}
	}
	return ctx.Err()
}
