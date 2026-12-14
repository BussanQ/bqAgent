package evalharness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"

	"bqagent/internal/agent"
	"bqagent/internal/qq"
	"bqagent/internal/server"
	"bqagent/internal/session"
	apptrace "bqagent/internal/trace"
	"bqagent/internal/weixin"
)

// Exercise the HTTP handler in memory or the async channel runner with a
// local delivery sink and the channel's actual state store. No transport I/O.
func runChannel(ctx context.Context, task Task, client agent.ChatCompletionClient, model string, opts agent.Options, e *Evidence) (string, error) {
	e.Channel = strings.TrimPrefix(task.Fixture, "channel-")
	switch e.Channel {
	case "http", "qq", "weixin":
	default:
		return "", fmt.Errorf("unsupported evaluation channel %q", e.Channel)
	}
	svc := server.NewService(server.ServiceOptions{
		WorkspaceRoot: opts.WorkspaceRoot, Client: client, Model: model, APIType: opts.APIType,
		SystemPrompt: "Reply briefly to this channel test.", RunTraceEnabled: true, DefaultMaxTurns: 30,
		Context: opts.Context, BashJobs: opts.BashJobs, InvestigationRoundLimit: opts.InvestigationRoundLimit,
		ToolDefinitions: opts.ToolDefinitions, Functions: opts.Functions,
	})
	message := "Channel test. " + task.Input
	if e.Channel == "http" {
		body, err := json.Marshal(map[string]string{"message": message})
		if err != nil {
			return "", err
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		server.NewHandler(server.HandlerOptions{Service: svc}).ServeHTTP(recorder, req)
		if recorder.Code != http.StatusOK {
			return "", fmt.Errorf("chat response status %d", recorder.Code)
		}
		var response server.TurnResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			return "", err
		}
		e.ChannelReply, e.SessionID, e.ChannelRunID = response.Reply, response.SessionID, response.RunID
	} else {
		dir := filepath.Join(opts.WorkspaceRoot, ".agent")
		peer := "eval-" + e.Channel
		options := server.ChannelTurnOptions{PeerKey: peer, DedupeKey: "inbound", Message: message, SendReply: func(_ context.Context, text string) error { e.ChannelReply = text; return nil }, SendProgress: func(context.Context, string) error { return nil }}
		if e.Channel == "qq" {
			store := qq.NewStateStore(dir)
			options.LoadState = func() (server.ChannelConversationState, error) {
				s, err := store.Load(peer)
				return server.ChannelConversationState{SessionID: s.SessionID, LastCompletedKey: s.LastCompletedKey, PendingKey: s.PendingKey, PendingReply: s.PendingReply}, err
			}
			options.SaveState = func(s server.ChannelConversationState) error {
				return store.Save(qq.ChatState{PeerKey: peer, SessionID: s.SessionID, LastCompletedKey: s.LastCompletedKey, PendingKey: s.PendingKey, PendingReply: s.PendingReply})
			}
		} else {
			store := weixin.NewChatStateStore(dir)
			options.LoadState = func() (server.ChannelConversationState, error) {
				s, err := store.Load(peer)
				return server.ChannelConversationState{SessionID: s.SessionID, LastCompletedKey: s.LastCompletedContextToken, PendingKey: s.PendingContextToken, PendingReply: s.PendingReply}, err
			}
			options.SaveState = func(s server.ChannelConversationState) error {
				return store.Save(weixin.ChatState{UserID: peer, SessionID: s.SessionID, LastCompletedContextToken: s.LastCompletedKey, PendingContextToken: s.PendingKey, PendingReply: s.PendingReply})
			}
		}
		if _, err := server.NewChannelTurnRunner(svc).Process(ctx, options); err != nil {
			return "", err
		}
		saved, err := options.LoadState()
		if err != nil {
			return "", err
		}
		if saved.LastCompletedKey != options.DedupeKey || saved.PendingReply != "" || saved.PendingKey != "" {
			return "", errors.New("channel delivery not settled")
		}
		e.SessionID = saved.SessionID
	}
	if err := e.checkSession(session.NewStore(opts.WorkspaceRoot), e.ChannelReply); err != nil {
		return e.ChannelReply, err
	}
	return e.ChannelReply, errors.Join(e.collectUsage(apptrace.NewStore(opts.WorkspaceRoot), e.ChannelRunID), e.readRunEvents(opts.WorkspaceRoot, e.ChannelRunID))
}
