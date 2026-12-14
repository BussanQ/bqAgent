package agent

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// Provider adapts streaming and non-streaming clients to the same iteration.
// Retries replace the current draft and usage calibrates the next token budget.
type Provider struct{ agent *Agent }

// invoke keeps all model calls on the same instrumented client. The purpose
// controls trace accounting. Only the main request receives a public token sink.
func (p Provider) invoke(ctx context.Context, purpose, model string, request modelRequest, onChunk func(string)) (AssistantMessage, error) {
	if err := ctx.Err(); err != nil {
		return AssistantMessage{}, err
	}
	ctx = context.WithValue(ctx, modelPurposeKey{}, purpose)
	client := p.agent.client
	if client == nil {
		return AssistantMessage{}, fmt.Errorf("model client is not configured")
	}
	if onChunk != nil {
		if streaming, ok := client.(chatCompletionStreamOptionsClient); ok {
			return streaming.CreateChatCompletionStreamWithOptions(ctx, model, request.messages, request.definitions, request.options, onChunk)
		}
		return client.CreateChatCompletionStream(ctx, model, request.messages, request.definitions, onChunk)
	}
	if purpose != "checkpoint" {
		if configured, ok := client.(chatCompletionOptionsClient); ok {
			return configured.CreateChatCompletionWithOptions(ctx, model, request.messages, request.definitions, request.options)
		}
	}
	return client.CreateChatCompletion(ctx, model, request.messages, request.definitions)
}

func (p Provider) complete(ctx, explorationCtx context.Context, state *runState, itemID string, request modelRequest) (AssistantMessage, string, error) {
	a := p.agent
	var onChunk func(string)
	var streamedText strings.Builder
	if a.stream {
		onChunk = func(chunk string) {
			streamedText.WriteString(chunk)
			state.emit(itemID, "message.updated", "draft", streamedText.String())
			if a.messageSink != nil {
				return
			}
			sink := a.tokenSink
			if sink == nil {
				sink = a.logWriter
			}
			if sink != nil {
				_, _ = io.WriteString(sink, chunk)
			}
		}
		explorationCtx = withStreamRetryObserver(explorationCtx, func() {
			if streamedText.Len() == 0 {
				return // Nothing visible to retract.
			}
			streamedText.Reset()
			state.emit(itemID, "message.updated", "draft", "")
			if a.messageSink == nil {
				sink := a.tokenSink
				if sink == nil {
					sink = a.logWriter
				}
				if sink != nil {
					_, _ = io.WriteString(sink, "\n\n[上游请求中断，正在重试；以下为重新生成的回复]\n\n")
				}
			}
		})
	}
	message, requestErr := p.invoke(explorationCtx, "main", a.model, request, onChunk)
	a.rememberServerPromptUsage(request.messages, request.definitions, request.options, message.Usage.PromptTokens)
	if requestErr == nil {
		requestErr = ctx.Err()
	}
	if requestErr == nil && strings.EqualFold(message.Completion.StopReason, "incomplete") && !message.Completion.OutputTruncated {
		requestErr = fmt.Errorf("model response incomplete: %s", firstNonBlank(message.Completion.IncompleteReason, "unspecified reason"))
	}

	partial := ""
	if requestErr != nil {
		partial = firstNonBlank(streamedText.String(), contentText(message.Content))
	}
	return message, partial, requestErr
}
