package runtime

import (
	"context"
	"strings"

	"bqagent/internal/agent"
	"bqagent/internal/session"
)

// Restore reads a leased session without settling it. Its caller owns the
// running status, including failures before the first model request.
func (c *Conversation) Restore(ctx context.Context, buildSessionContext SessionContextBuilder) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stablePrompt := agent.NewFrozenPromptSnapshot(c.Prompt.Stable, c.Prompt.SessionContext)
	savedSession := c.Session
	if savedSession == nil {
		snapshot, err := resolvePromptSnapshot(stablePrompt, buildSessionContext)
		if err != nil {
			return err
		}
		return c.EnsurePromptSnapshot(snapshot, 0)
	}
	messages, usingWorkingContext, err := savedSession.LoadResumableMessages()
	// Lazy migration can move a legacy summary into the compact journal.
	if err == nil && (usingWorkingContext || savedSession.TranscriptMode() == session.TranscriptModeCompact) {
		var migrated bool
		messages, migrated = migrateSyntheticSummaryRoles(messages)
		if migrated {
			err = savedSession.SaveWorkingMessages(messages)
		}
	}
	meta := savedSession.Meta()
	promptMatches := meta.PromptSchemaVersion == PromptSchemaVersion &&
		meta.PromptStableHash == stablePrompt.StableHash && meta.PromptMessageCount > 0
	if err == nil && !usingWorkingContext && promptMatches {
		if checkpoint, checkpointErr := savedSession.LoadCheckpoint(); checkpointErr == nil {
			if provenance, provenanceErr := savedSession.LoadTranscriptProvenance(); provenanceErr == nil && checkpointCanRestore(checkpoint, stablePrompt, provenance) {
				messages = restoreCheckpointMessages(messages, checkpoint, meta.PromptMessageCount)
			}
		}
	}

	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.Messages = messages
	c.UsingWorkingContext = usingWorkingContext
	if promptMatches {
		if restored, ok := promptSnapshotFromMessages(messages, meta.PromptMessageCount, stablePrompt.StableHash); ok {
			c.Prompt = restored
			return nil
		}
	}
	snapshot, err := resolvePromptSnapshot(stablePrompt, buildSessionContext)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	previousCount := legacyPromptMessageCount(messages)
	if meta.PromptSchemaVersion == PromptSchemaVersion && meta.PromptMessageCount > 0 {
		previousCount = meta.PromptMessageCount
	}
	if err := c.EnsurePromptSnapshot(snapshot, previousCount); err != nil {
		return err
	}
	return savedSession.SetPromptSnapshot(PromptSchemaVersion, snapshot.StableHash, snapshot.MessageCount())
}

func resolvePromptSnapshot(stablePrompt agent.PromptSnapshot, buildSessionContext SessionContextBuilder) (agent.PromptSnapshot, error) {
	sessionContext := stablePrompt.SessionContext
	if buildSessionContext != nil {
		var err error
		sessionContext, err = buildSessionContext()
		if err != nil {
			return agent.PromptSnapshot{}, err
		}
	}
	return agent.NewFrozenPromptSnapshot(stablePrompt.Stable, sessionContext), nil
}

func (conversation *Conversation) EnsurePromptSnapshot(snapshot agent.PromptSnapshot, previousCount int) error {
	snapshot = agent.NewFrozenPromptSnapshot(snapshot.Stable, snapshot.SessionContext)
	promptMessages := snapshot.Messages()
	removeCount := previousCount
	existingCount := legacyPromptMessageCount(conversation.Messages)
	if removeCount <= 0 || removeCount > existingCount {
		removeCount = existingCount
	}

	updated := make([]map[string]any, 0, len(promptMessages)+len(conversation.Messages)-removeCount)
	updated = append(updated, promptMessages...)
	updated = append(updated, conversation.Messages[removeCount:]...)
	conversation.Messages = updated
	conversation.Prompt = snapshot
	if conversation.Session == nil {
		return nil
	}
	if len(updated) == len(promptMessages) && removeCount == 0 {
		return conversation.Session.RecordMessages(promptMessages...)
	}
	if conversation.UsingWorkingContext || conversation.Session.TranscriptMode() == session.TranscriptModeFull {
		return conversation.Session.SaveWorkingMessages(updated)
	}
	return conversation.Session.RewriteMessages(updated)
}

func (conversation *Conversation) EnsureSystemMessage(systemPrompt string) error {
	snapshot := agent.NewFrozenPromptSnapshot(systemPrompt, "")
	if restored, ok := promptSnapshotFromMessages(conversation.Messages, 1, snapshot.StableHash); ok {
		conversation.Prompt = restored
		return nil
	}
	return conversation.EnsurePromptSnapshot(snapshot, legacyPromptMessageCount(conversation.Messages))
}

func checkpointCanRestore(checkpoint session.ContextCheckpoint, prompt agent.PromptSnapshot, provenance session.TranscriptProvenance) bool {
	if checkpoint.PromptStableHash != "" && checkpoint.PromptStableHash != prompt.StableHash {
		return false
	}
	if checkpoint.PromptStableHash == "" && strings.TrimSpace(checkpoint.SystemPrompt) != "" && stablePrompt(checkpoint.SystemPrompt) != stablePrompt(prompt.Combined()) {
		return false
	}
	if checkpoint.SourceTranscriptSHA256 != "" {
		return checkpoint.SourceTranscriptSHA256 == provenance.SHA256 && checkpoint.SourceTranscriptSize == provenance.Size
	}
	return !checkpoint.UpdatedAt.Before(provenance.ModTime)
}

func restoreCheckpointMessages(messages []map[string]any, checkpoint session.ContextCheckpoint, promptMessageCount int) []map[string]any {
	if strings.TrimSpace(checkpoint.Summary) == "" || len(checkpoint.TailMessages) == 0 {
		return messages
	}

	availablePromptCount := legacyPromptMessageCount(messages)
	if promptMessageCount <= 0 || promptMessageCount > availablePromptCount {
		promptMessageCount = availablePromptCount
	}
	restored := make([]map[string]any, 0, len(checkpoint.TailMessages)+promptMessageCount+1)
	if promptMessageCount > 0 {
		restored = append(restored, messages[:promptMessageCount]...)
	}
	restored = append(restored, map[string]any{
		"role":    "system",
		"content": agent.EarlierConversationSummaryPrefix + checkpoint.Summary,
	})
	for _, message := range checkpoint.TailMessages {
		copyMessage := make(map[string]any, len(message))
		for key, value := range message {
			copyMessage[key] = value
		}
		restored = append(restored, copyMessage)
	}
	return restored
}

// migrateSyntheticSummaryRoles repairs working snapshots written by older
// versions. Synthetic summaries are context, not assistant replies; keeping
// them as assistant messages before the first user turn is rejected by
// providers that require every assistant message to belong to a user turn.
func migrateSyntheticSummaryRoles(messages []map[string]any) ([]map[string]any, bool) {
	var migrated []map[string]any
	for index, message := range messages {
		role, _ := message["role"].(string)
		content, _ := message["content"].(string)
		if role != "assistant" || !strings.HasPrefix(content, agent.EarlierConversationSummaryPrefix) {
			continue
		}
		if migrated == nil {
			migrated = append([]map[string]any(nil), messages...)
		}
		copyMessage := make(map[string]any, len(message))
		for key, value := range message {
			copyMessage[key] = value
		}
		copyMessage["role"] = "system"
		migrated[index] = copyMessage
	}
	if migrated == nil {
		return messages, false
	}
	return migrated, true
}

func stablePrompt(prompt string) string {
	if index := strings.Index(prompt, "\n\n# Relevant structured memory\n"); index >= 0 {
		return prompt[:index]
	}
	return prompt
}

func splitLegacySystemPrompt(prompt string) (string, string) {
	marker := "\n\n# Relevant structured memory\n"
	if index := strings.Index(prompt, marker); index >= 0 {
		return prompt[:index], prompt[index+2:]
	}
	return prompt, ""
}

func legacyPromptMessageCount(messages []map[string]any) int {
	count := 0
	for _, message := range messages {
		role, _ := message["role"].(string)
		if role != "system" {
			break
		}
		content, _ := message["content"].(string)
		if strings.HasPrefix(content, agent.EarlierConversationSummaryPrefix) {
			break
		}
		count++
	}
	return count
}

func promptSnapshotFromMessages(messages []map[string]any, messageCount int, stableHash string) (agent.PromptSnapshot, bool) {
	if messageCount < 1 || messageCount > 2 || len(messages) < messageCount {
		return agent.PromptSnapshot{}, false
	}
	stableRole, _ := messages[0]["role"].(string)
	stable, stableOK := messages[0]["content"].(string)
	if stableRole != "system" || !stableOK {
		return agent.PromptSnapshot{}, false
	}
	sessionContext := ""
	if messageCount == 2 {
		contextRole, _ := messages[1]["role"].(string)
		var contextOK bool
		sessionContext, contextOK = messages[1]["content"].(string)
		if contextRole != "system" || !contextOK || strings.HasPrefix(sessionContext, agent.EarlierConversationSummaryPrefix) {
			return agent.PromptSnapshot{}, false
		}
	}
	snapshot := agent.NewFrozenPromptSnapshot(stable, sessionContext)
	return snapshot, snapshot.StableHash == stableHash
}
