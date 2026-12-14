package runtime

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"

	"bqagent/internal/agent"
	"bqagent/internal/session"
	"bqagent/internal/transcript"
)

type Conversation struct {
	Session             *session.Session
	Messages            []map[string]any
	UsingWorkingContext bool
	Prompt              agent.PromptSnapshot
}

const PromptSchemaVersion = 1

type SessionContextBuilder func() (string, error)

func PrepareConversation(store *session.Store, sessionID string, createOptions *session.CreateOptions, systemPrompt string) (*Conversation, error) {
	stable, sessionContext := splitLegacySystemPrompt(systemPrompt)
	return PrepareConversationWithPrompt(store, sessionID, createOptions, agent.NewFrozenPromptSnapshot(stable, sessionContext), nil)
}

// PrepareConversationWithPrompt restores an existing prompt snapshot when its
// stable hash still matches. The session context builder is deliberately lazy:
// mutable memory is read only for a new snapshot, never on an ordinary resume.
func PrepareConversationWithPrompt(store *session.Store, sessionID string, createOptions *session.CreateOptions, stablePrompt agent.PromptSnapshot, buildSessionContext SessionContextBuilder) (*Conversation, error) {
	var (
		savedSession *session.Session
		err          error
	)

	sessionID = strings.TrimSpace(sessionID)
	switch {
	case sessionID != "":
		if store == nil {
			return nil, errors.New("session store is required when session_id is set")
		}
		savedSession, err = store.Open(sessionID)
		if err != nil && errors.Is(err, os.ErrNotExist) && createOptions != nil {
			log.Printf("session %s not found on disk; starting fresh session", sessionID)
			savedSession, err = store.Create(*createOptions)
		}
	case createOptions != nil:
		savedSession, err = store.Create(*createOptions)
	}
	if err != nil {
		return nil, err
	}

	return PrepareSession(savedSession, stablePrompt, buildSessionContext)
}

// PrepareSession uses the session reloaded under the caller's writer lease.
func PrepareSession(savedSession *session.Session, stablePrompt agent.PromptSnapshot, buildSessionContext SessionContextBuilder) (*Conversation, error) {

	if savedSession != nil {
		if err := savedSession.MarkRunning(); err != nil {
			return nil, err
		}
	}
	c := &Conversation{Session: savedSession, Prompt: stablePrompt}
	if err := c.Restore(context.Background(), buildSessionContext); err != nil {
		return nil, errors.Join(err, c.MarkFailed(err))
	}
	return c, nil
}

func (conversation *Conversation) AddUserMessage(content string) error {
	userMessage := map[string]any{"role": "user", "content": content}
	conversation.Messages = append(conversation.Messages, userMessage)
	if conversation.Session != nil {
		return conversation.Session.RecordMessage(userMessage)
	}
	return nil
}

// AddUserMessageWithImages appends a user message that may carry images. With no
// images the content stays a plain string (identical to AddUserMessage); with
// images the content becomes an OpenAI multimodal array of text + image_url
// parts, each image inlined as a base64 data URI. The full message (including the
// base64 payload) is recorded to the transcript so resume reconstructs it.
func (conversation *Conversation) AddUserMessageWithImages(content string, images []agent.ImageAttachment) error {
	return conversation.AddSubmission(content, images, "")
}

func (conversation *Conversation) AddSubmission(content string, images []agent.ImageAttachment, id string) error {
	userMessage := map[string]any{"role": "user", "content": UserMessageContent(content, images)}
	if id != "" {
		userMessage[transcript.SubmissionKey] = id
	}
	conversation.Messages = append(conversation.Messages, userMessage)
	if conversation.Session != nil {
		return conversation.Session.RecordMessage(userMessage)
	}
	return nil
}

// UserMessageContent builds the same persisted content for a new turn or a correction.
func UserMessageContent(content string, images []agent.ImageAttachment) any {
	if len(images) == 0 {
		return content
	}
	parts := make([]any, 0, len(images)+1)
	if strings.TrimSpace(content) != "" {
		parts = append(parts, map[string]any{"type": "text", "text": content})
	}
	for _, image := range images {
		if len(image.Data) == 0 {
			continue
		}
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": image.DataURL()},
		})
	}
	if len(parts) == 0 {
		return content
	}
	return parts
}

func (conversation *Conversation) Recorder() agent.MessageRecorder {
	if conversation == nil || conversation.Session == nil {
		return nil
	}
	return conversation.Session
}

func (conversation *Conversation) MarkCompleted() error {
	if conversation == nil || conversation.Session == nil {
		return nil
	}
	return conversation.Session.MarkCompleted()
}

func (conversation *Conversation) SaveWorkingContext() error {
	if conversation == nil || conversation.Session == nil {
		return nil
	}
	if err := conversation.Session.SaveWorkingContext(conversation.Messages); err != nil {
		return err
	}
	conversation.UsingWorkingContext = true
	return nil
}

func (conversation *Conversation) MarkFailed(err error) error {
	if conversation == nil || conversation.Session == nil {
		return nil
	}
	return conversation.Session.MarkFailed(err)
}
