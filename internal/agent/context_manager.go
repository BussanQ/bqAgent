package agent

import (
	"context"
	"fmt"

	"bqagent/internal/tools"
)

// ContextManager exposes the provider request separately from the resumable
// history. Temporary review feedback is never written to a checkpoint.
type ContextManager struct{ agent *Agent }

type modelRequest struct {
	messages    []map[string]any
	definitions []tools.Definition
	options     ChatCompletionOptions
}

func (m ContextManager) prepare(ctx context.Context, messages []map[string]any, guard *loopGuard, review []map[string]any) (modelRequest, []map[string]any, error) {
	a := m.agent
	definitions := guard.filterDefinitions(a.toolDefinitionsForRun())
	options := ChatCompletionOptions{ReasoningEffort: a.reasoningEffort, ServiceTier: a.serviceTier}
	options.PromptCache = buildPromptCacheOptions(a.apiType, a.model, a.prompt, definitions, options)
	request, history, err := a.buildTurnRequest(ctx, messages, definitions, options, review)
	if err != nil {
		return modelRequest{}, messages, err
	}
	if err := a.recordRequestTaskContext(messages, history); err != nil {
		return modelRequest{}, messages, err
	}
	return modelRequest{messages: request, definitions: definitions, options: options}, history, nil
}

type protectedMessageKey struct{}

// protectedMessages returns the messages (task snapshot, checkpoint
// instruction) whose tokens are reserved as fixed request overhead while the
// rest of the conversation is budgeted. They are never persisted in history.
func protectedMessages(ctx context.Context) []map[string]any {
	messages, _ := ctx.Value(protectedMessageKey{}).([]map[string]any)
	return messages
}

// The rejected draft is optional when space is tight. Only the repair
// request sees the review. Keep it out of history and checkpoints.
func (a *Agent) buildTurnRequest(ctx context.Context, messages []map[string]any, defs []tools.Definition, opts ChatCompletionOptions, review []map[string]any) (request, history []map[string]any, err error) {
	// Try the draft only on the uncompressed path. Even a successful
	// compaction can summarize real history and publish a checkpoint.
	if len(review) == 2 && a.contextConfig.Enabled {
		candidate := repairToolHistory(duplicateMessages(messages))
		if header, state := a.taskContextParts(ctx); header != "" {
			pending, found := pendingTaskContext(messages, header, state)
			if !found {
				pending = map[string]any{"role": "developer", "content": header + state}
			}
			if pending != nil {
				candidate = append(candidate, pending)
			}
		}
		request = append(candidate, review...)
		m := a.measureRequestTokens(ctx, request, defs, opts, false)
		if m.tokens < a.contextConfig.CompressionTriggerTokens {
			a.logContextBudget(ctx, len(messages), len(request), len(request), m, false, false)
			return request, request[:len(candidate):len(candidate)], nil
		}
		review = review[1:]
	}
	request, _, err = a.buildRequestMessagesWithTail(ctx, messages, defs, opts, review)
	if err != nil {
		return nil, nil, err
	}
	n := len(request) - len(review)
	return request, request[:n:n], nil
}

// buildRequestMessagesChecked keeps previously sent task context in history so
// the request prefix stays stable. Unchanged context stays at its original
// position; a task state change appends a state-only update and an instruction
// change appends a full snapshot. Compaction drops them all and protects the
// complete current snapshot as the final message, never clipped. If fixed
// prompt, tools and snapshot alone exceed the provider input limit, it returns
// an error instead of sending an oversized request.
func (a *Agent) buildRequestMessagesChecked(ctx context.Context, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (request []map[string]any, compacted []map[string]any, err error) {
	return a.buildRequestMessagesWithTail(ctx, messages, definitions, options, nil)
}

// buildRequestMessagesWithTail additionally reserves budget for tail messages
// (e.g. the checkpoint instruction) and always appends them last, after any
// task context.
func (a *Agent) buildRequestMessagesWithTail(ctx context.Context, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, tail []map[string]any) (request []map[string]any, compacted []map[string]any, err error) {
	rawCount := len(messages)
	sanitized := repairToolHistory(duplicateMessages(messages))
	var protected []map[string]any
	if header, state := a.taskContextParts(ctx); header != "" {
		text := header + state
		if pending, found := pendingTaskContext(messages, header, state); found {
			candidate := append([]map[string]any{}, sanitized...)
			if pending != nil {
				candidate = append(candidate, pending)
			}
			candidate = append(candidate, tail...)
			if !a.contextConfig.Enabled {
				return candidate, nil, nil
			}
			measurement := a.measureRequestTokens(ctx, candidate, definitions, options, false)
			limit := a.contextConfig.MaxInputTokens - a.contextConfig.ResponseReserveTokens
			if measurement.tokens < a.contextConfig.CompressionTriggerTokens && measurement.tokens <= limit {
				a.logContextBudget(ctx, len(messages), len(candidate), len(candidate), measurement, false, false)
				return candidate, nil, nil
			}
			// Compaction already changes the prefix. Drop earlier snapshots and
			// updates, and reserve the complete current snapshot below, outside
			// the prunable history.
			messages = sanitized[:0]
			for _, message := range sanitized {
				if !isTaskContextMessage(message) {
					messages = append(messages, message)
				}
			}
			sanitized = messages
			defer func() {
				if err == nil && compacted == nil {
					compacted = messages
				}
			}()
		}
		protected = append(protected, map[string]any{"role": "developer", "content": text})
	}
	protected = append(protected, tail...)
	if !a.contextConfig.Enabled {
		return append(sanitized, protected...), nil, nil
	}
	limit := a.contextConfig.MaxInputTokens - a.contextConfig.ResponseReserveTokens
	protectedCtx := context.WithValue(ctx, protectedMessageKey{}, protected)
	fixed := sanitized[:leadingPromptMessageCount(sanitized)]
	// The limit check uses the same measurement authority as compaction (the
	// provider's count once the estimate nears the trigger, else the local
	// estimate), so it adds no extra network count for small requests.
	if len(protected) > 0 {
		if m := a.measureRequestTokens(protectedCtx, fixed, definitions, options, false); m.tokens > limit {
			return nil, nil, fmt.Errorf("context budget too small: fixed prompt, tools and protected messages need about %d tokens (%s), above the %d-token request limit; raise the context limit or shorten the task record", m.tokens, m.source, limit)
		}
	}
	var measurement requestTokenMeasurement
	request, compacted, measurement = a.budgetSanitized(protectedCtx, sanitized, rawCount, definitions, options)
	if latestUserMessageIndex(sanitized) >= 0 && latestUserMessageIndex(request) < 0 {
		return nil, nil, fmt.Errorf("context compaction lost the latest user request; refusing to send a prompt-only request")
	}
	if measurement.tokens > limit {
		return nil, nil, fmt.Errorf("context budget too small: request still needs about %d tokens (%s) after compaction, above the %d-token request limit; protected messages and latest input cannot be reduced further", measurement.tokens, measurement.source, limit)
	}
	if compacted != nil {
		a.saveContextCheckpoint(compacted)
	}
	return append(append([]map[string]any{}, request...), protected...), compacted, nil
}
