package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"bqagent/internal/tools"
)

type openAIResponseRequest struct {
	ServiceTier    string                   `json:"service_tier,omitempty"`
	Model          string                   `json:"model"`
	Input          []any                    `json:"input"`
	Tools          []openAIResponseTool     `json:"tools,omitempty"`
	ToolChoice     string                   `json:"tool_choice,omitempty"`
	Text           map[string]any           `json:"text,omitempty"`
	Reasoning      *openAIResponseReasoning `json:"reasoning,omitempty"`
	PromptCacheKey string                   `json:"prompt_cache_key,omitempty"`
	Stream         bool                     `json:"stream,omitempty"`
}

type openAIResponseReasoning struct {
	Effort ReasoningEffort `json:"effort"`
}

type openAIResponseTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type openAIResponseUsage struct {
	InputTokens        *int `json:"input_tokens"`
	OutputTokens       *int `json:"output_tokens"`
	TotalTokens        int  `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

type openAIResponseOutput struct {
	Phase     string          `json:"phase,omitempty"`
	Raw       json.RawMessage `json:"-"`
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

func (item *openAIResponseOutput) UnmarshalJSON(data []byte) error {
	type plain openAIResponseOutput
	if err := json.Unmarshal(data, (*plain)(item)); err != nil {
		return err
	}
	item.Raw = append(json.RawMessage(nil), data...)
	return nil
}

type openAIResponseError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

type openAIResponseEnvelope struct {
	Error             openAIResponseError `json:"error"`
	EndTurn           *bool               `json:"end_turn,omitempty"`
	Status            string              `json:"status"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details,omitempty"`
	Output []openAIResponseOutput `json:"output"`
	Usage  openAIResponseUsage    `json:"usage"`
}

func completionFromOpenAIResponse(response openAIResponseEnvelope) CompletionState {
	state := CompletionState{StopReason: strings.TrimSpace(response.Status), EndTurn: response.EndTurn}
	if response.IncompleteDetails != nil {
		state.IncompleteReason = strings.TrimSpace(response.IncompleteDetails.Reason)
	}
	state.OutputTruncated = strings.EqualFold(state.StopReason, "incomplete") &&
		(strings.EqualFold(state.IncompleteReason, "max_output_tokens") || strings.EqualFold(state.IncompleteReason, "max_tokens"))
	return state
}

func (c *Client) createOpenAIResponse(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (AssistantMessage, error) {
	payload, err := buildOpenAIResponseRequest(model, messages, definitions, options, false)
	if err != nil {
		return AssistantMessage{}, &ProviderError{Category: ProviderErrorRequest, Message: "build responses request", Cause: err}
	}
	response, err := c.doJSONRequest(ctx, c.baseURL+"/responses", payload, false, "responses request")
	if err != nil {
		return AssistantMessage{}, err
	}
	defer response.Body.Close()

	var decoded openAIResponseEnvelope
	if err := json.NewDecoder(limitProviderReader(response.Body, maxProviderResponseBytes)).Decode(&decoded); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return AssistantMessage{}, providerTransportError(ctx, err)
		}
		return AssistantMessage{}, providerProtocolError("decode responses response", err)
	}
	if decoded.Status == "failed" || decoded.Error.Message != "" || decoded.Error.Code != "" {
		return AssistantMessage{}, providerStreamEventError(firstNonBlank(strings.TrimSpace(decoded.Error.Message), decoded.Error.Code, decoded.Error.Type, "upstream reported response.failed"), firstNonBlank(decoded.Error.Code, decoded.Error.Type))
	}
	return assistantFromOpenAIResponse(decoded), nil
}

func (c *Client) createOpenAIResponseStream(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, state *streamAttemptState, onChunk func(string)) (AssistantMessage, error) {
	payload, err := buildOpenAIResponseRequest(model, messages, definitions, options, true)
	if err != nil {
		return AssistantMessage{}, &ProviderError{Category: ProviderErrorRequest, Message: "build responses stream request", Cause: err}
	}
	response, err := c.doJSONRequest(ctx, c.baseURL+"/responses", payload, true, "responses stream request")
	if err != nil {
		return AssistantMessage{}, err
	}
	defer response.Body.Close()

	type partialCall struct {
		id        string
		name      string
		itemID    string
		callID    string
		added     bool
		arguments strings.Builder
	}
	content := strings.Builder{}
	calls := map[int]*partialCall{}
	callByIdentity := map[string]int{}
	// resolveCall locates a call by output_index and/or item identity. A missing
	// output_index is never treated as 0: it is only accepted when a known
	// item_id/call_id locates the call. Conflicting identities are rejected so
	// distinct calls cannot be merged or silently overwritten. When the event has
	// no payload and nothing locates it, it is ignored (nil, nil).
	resolveCall := func(index *int, itemID, callID string, hasPayload bool) (*partialCall, error) {
		if index != nil && *index < 0 {
			return nil, providerProtocolError("responses stream invalid output_index", fmt.Errorf("negative output_index %d", *index))
		}
		key := 0
		if index != nil {
			key = *index
		}
		located := index != nil
		for _, identity := range []string{"item:" + itemID, "call:" + callID} {
			if identity == "item:" || identity == "call:" {
				continue
			}
			other, ok := callByIdentity[identity]
			if !ok {
				continue
			}
			if !located {
				key, located = other, true
			} else if other != key {
				return nil, providerProtocolError("responses stream tool call identity conflict", fmt.Errorf("%s is bound to output_index %d, got %d", identity, other, key))
			}
		}
		if !located {
			if !hasPayload {
				return nil, nil
			}
			return nil, providerProtocolError("responses stream tool call missing output_index", fmt.Errorf("item_id %q, call_id %q does not match a known tool call", itemID, callID))
		}
		call := calls[key]
		if call != nil && ((call.itemID != "" && itemID != "" && call.itemID != itemID) || (call.callID != "" && callID != "" && call.callID != callID)) {
			return nil, providerProtocolError("responses stream tool call identity conflict", fmt.Errorf("output_index %d is already bound to a different tool call", key))
		}
		if call == nil {
			call = &partialCall{}
			calls[key] = call
		}
		if itemID != "" {
			call.itemID = itemID
			callByIdentity["item:"+itemID] = key
		}
		if callID != "" {
			call.callID = callID
			callByIdentity["call:"+callID] = key
		}
		return call, nil
	}
	// eventItemID merges the item id carried by the item and by the event.
	eventItemID := func(item, event string) (string, error) {
		if item != "" && event != "" && item != event {
			return "", providerProtocolError("responses stream tool call identity conflict", fmt.Errorf("item.id %q differs from item_id %q", item, event))
		}
		return firstNonBlank(item, event), nil
	}
	usage := TokenUsage{}
	completion := CompletionState{}
	sawTerminal := false
	var finalOutput []openAIResponseOutput
	messageItems := map[int]openAIResponseOutput{}
	messageDeltas := map[int]string{}
	// A reasoning item can carry raw streamed text, a summary, or only
	// opaque content. Its opening event alone cannot distinguish these.
	type reasoningItem struct {
		index int
		id    string
	}
	reasoningItems := map[reasoningItem]bool{}
	rawReasoningIDs := map[string]bool{}
	rawReasoningIndexes := map[int]string{}
	eventCounts := map[string]int{}

	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		if providerBodyExceeded(response.Body) {
			break
		}
		line := scanner.Text()
		reportStreamLine(ctx, line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var event struct {
			Type        string                 `json:"type"`
			Message     string                 `json:"message"`
			Delta       string                 `json:"delta"`
			Arguments   *string                `json:"arguments"`
			OutputIndex *int                   `json:"output_index"`
			ItemID      string                 `json:"item_id"`
			Item        openAIResponseOutput   `json:"item"`
			Response    openAIResponseEnvelope `json:"response"`
			Error       openAIResponseError    `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return AssistantMessage{}, providerProtocolError("invalid responses stream event", err)
		}
		reportStreamEvent(ctx, event.Type)
		eventCounts[event.Type]++
		messageIndex := 0
		if event.OutputIndex != nil {
			messageIndex = *event.OutputIndex
		}
		if event.Type == "response.failed" || event.Type == "error" {
			message := firstNonBlank(strings.TrimSpace(event.Response.Error.Message), strings.TrimSpace(event.Error.Message), strings.TrimSpace(event.Message), event.Response.Error.Code, event.Response.Error.Type, event.Error.Code, event.Error.Type)
			if message == "" {
				message = "upstream reported " + event.Type
			}
			return AssistantMessage{}, providerStreamEventError(message, firstNonBlank(event.Response.Error.Code, event.Response.Error.Type, event.Error.Code, event.Error.Type, event.Type))
		}
		if (event.Type == "response.output_item.added" || event.Type == "response.output_item.done") && event.Item.Type == "reasoning" {
			reasoningItems[reasoningItem{messageIndex, event.Item.ID}] = true
		}
		eventUsage := tokenUsageFromOpenAIResponse(event.Response.Usage)
		beginStreamUsage(ctx, eventUsage)
		switch event.Type {
		case "response.output_text.delta":
			if event.Delta != "" {
				state.markSemantic(ctx)
			}
			content.WriteString(event.Delta)
			messageDeltas[messageIndex] += event.Delta
			if onChunk != nil {
				onChunk(event.Delta)
			}
		case "response.output_item.added":
			if event.Item.Type != "function_call" {
				messageItems[messageIndex] = event.Item
			}
			if event.Item.Type == "function_call" {
				state.markSemantic(ctx)
				itemID, err := eventItemID(event.Item.ID, event.ItemID)
				if err != nil {
					return AssistantMessage{}, err
				}
				call, err := resolveCall(event.OutputIndex, itemID, event.Item.CallID, true)
				if err != nil {
					return AssistantMessage{}, err
				}
				if call.added {
					return AssistantMessage{}, providerProtocolError("responses stream duplicate tool call", fmt.Errorf("tool call %q was added twice", call.id))
				}
				call.added = true
				call.id, call.name = firstNonBlank(event.Item.CallID, event.Item.ID, call.id), event.Item.Name
			}
		case "response.function_call_arguments.delta":
			if event.Delta != "" {
				state.markSemantic(ctx)
			}
			call, err := resolveCall(event.OutputIndex, event.ItemID, "", event.Delta != "")
			if err != nil {
				return AssistantMessage{}, err
			}
			if call == nil {
				continue
			}
			call.arguments.WriteString(event.Delta)
			reportOutputDelta(ctx, event.Delta)
		case "response.function_call_arguments.done":
			if event.Arguments != nil {
				state.semanticOutput = true
				call, err := resolveCall(event.OutputIndex, event.ItemID, "", *event.Arguments != "")
				if err != nil {
					return AssistantMessage{}, err
				}
				if call != nil {
					if *event.Arguments != "" && call.arguments.String() != *event.Arguments {
						reportModelProgress(ctx)
					}
					call.arguments.Reset()
					call.arguments.WriteString(*event.Arguments)
				}
			}
		case "response.output_item.done":
			if event.Item.Type != "function_call" {
				messageItems[messageIndex] = event.Item
			}
			if event.Item.Type == "function_call" {
				state.markSemantic(ctx)
				itemID, err := eventItemID(event.Item.ID, event.ItemID)
				if err != nil {
					return AssistantMessage{}, err
				}
				call, err := resolveCall(event.OutputIndex, itemID, event.Item.CallID, true)
				if err != nil {
					return AssistantMessage{}, err
				}
				if call.name != "" && event.Item.Name != "" && call.name != event.Item.Name {
					return AssistantMessage{}, providerProtocolError("responses stream tool call identity conflict", fmt.Errorf("tool name changed from %q to %q", call.name, event.Item.Name))
				}
				call.id = firstNonBlank(event.Item.CallID, event.Item.ID, call.id)
				call.name = firstNonBlank(event.Item.Name, call.name)
				if event.Item.Arguments != "" {
					call.arguments.Reset()
					call.arguments.WriteString(event.Item.Arguments)
				}
			}
		case "response.completed", "response.incomplete":
			sawTerminal = true
			finalOutput = event.Response.Output
			usage = eventUsage
			completion = completionFromOpenAIResponse(event.Response)
			if event.Type == "response.incomplete" && completion.StopReason == "" {
				completion.StopReason = "incomplete"
				completion.OutputTruncated = strings.EqualFold(completion.IncompleteReason, "max_output_tokens") || strings.EqualFold(completion.IncompleteReason, "max_tokens")
			}
		}
		if strings.Contains(event.Type, "reasoning") && strings.HasSuffix(event.Type, ".delta") && event.Delta != "" {
			state.markSemantic(ctx)
			// Only raw reasoning text means the reasoning tokens were generated
			// in the stream; a summary is written after hidden reasoning.
			if strings.Contains(event.Type, "summary") {
				reportReasoningSummaryDelta(ctx, event.Delta)
			} else {
				if event.ItemID != "" {
					rawReasoningIDs[event.ItemID] = true
				}
				if event.OutputIndex != nil || event.ItemID == "" {
					rawReasoningIndexes[messageIndex] = event.ItemID
				}
				reportReasoningDelta(ctx, event.Delta)
			}
		}
		reportLiveTokenUsage(ctx, eventUsage)
		if sawTerminal {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return AssistantMessage{}, providerTransportError(ctx, err)
	}
	if !sawTerminal {
		incomplete := &IncompleteStreamError{Provider: "responses", Reason: "missing response.completed or response.incomplete event"}
		return AssistantMessage{}, providerProtocolError(incomplete.Error(), incomplete)
	}

	for index, item := range finalOutput {
		if item.Type == "reasoning" {
			reasoningItems[reasoningItem{index, item.ID}] = true
		}
	}
	for item := range reasoningItems {
		rawID, streamedAtIndex := rawReasoningIndexes[item.index]
		if rawReasoningIDs[item.id] || (streamedAtIndex && (rawID == "" || item.id == "" || rawID == item.id)) {
			continue
		}
		reportHiddenReasoning(ctx)
		break
	}

	message := AssistantMessage{Role: "assistant", Content: content.String(), Completion: completion, Usage: usage}
	indexes := make([]int, 0, len(calls))
	for index := range calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		call := calls[index]
		message.ToolCalls = append(message.ToolCalls, ToolCall{
			ID: call.id, Type: "function",
			Function: FunctionCall{Name: call.name, Arguments: call.arguments.String()},
		})
	}
	// The terminal response contains the final output snapshot. Prefer it to
	// accumulated deltas, which compatible providers may revise or repeat.
	// Compatible providers may send an empty output array even after emitting
	// text or tool calls. Treat it like an omitted snapshot, not a retraction.
	if len(finalOutput) > 0 {
		final := assistantFromOpenAIResponse(openAIResponseEnvelope{Output: finalOutput})
		message.ToolCalls, message.ResponseItems, message.Phase = final.ToolCalls, final.ResponseItems, final.Phase
		message.Content = final.Content
		if final.Content != "" {
			if content.Len() == 0 && onChunk != nil {
				onChunk(final.DisplayContent())
			}
		}
	} else if len(messageItems) > 0 {
		// Some compatible streams omit terminal output. Reconstruct item order
		// from output_index, keeping the final function arguments already parsed.
		for index, text := range messageDeltas {
			if _, exists := messageItems[index]; !exists && calls[index] == nil {
				// A provider may emit reasoning items and text deltas without
				// the corresponding message-added event.
				raw, _ := json.Marshal(map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text}}})
				var item openAIResponseOutput
				_ = json.Unmarshal(raw, &item)
				messageItems[index] = item
			}
		}
		for index, call := range calls {
			raw, _ := json.Marshal(map[string]any{"type": "function_call", "call_id": call.id, "name": call.name, "arguments": call.arguments.String()})
			messageItems[index] = openAIResponseOutput{Type: "function_call", CallID: call.id, Name: call.name, Arguments: call.arguments.String(), Raw: raw}
		}
		ordered := make([]int, 0, len(messageItems))
		for index := range messageItems {
			ordered = append(ordered, index)
		}
		sort.Ints(ordered)
		var output []openAIResponseOutput
		for _, index := range ordered {
			item := messageItems[index]
			if item.Type == "message" && len(item.Content) == 0 && messageDeltas[index] != "" {
				var raw map[string]any
				_ = json.Unmarshal(item.Raw, &raw)
				if raw == nil {
					raw = map[string]any{"type": "message", "role": "assistant", "phase": item.Phase}
				}
				raw["content"] = []any{map[string]any{"type": "output_text", "text": messageDeltas[index]}}
				encoded, _ := json.Marshal(raw)
				_ = json.Unmarshal(encoded, &item)
			}
			output = append(output, item)
		}
		final := assistantFromOpenAIResponse(openAIResponseEnvelope{Output: output})
		message.ResponseItems, message.Phase = final.ResponseItems, final.Phase
		message.Content = final.Content
		if final.Content != "" {
			if content.Len() == 0 && onChunk != nil {
				onChunk(final.DisplayContent())
			}
		}
	}
	diagnostics, _ := json.Marshal(map[string]any{
		"events": eventCounts, "terminal_output_present": finalOutput != nil,
		"terminal_output_items": len(finalOutput), "stream_text_bytes": content.Len(),
		"stream_tool_calls": len(calls), "stream_message_items": len(messageItems),
	})
	message.ResponseDiagnostics = string(diagnostics)
	message.normalizeInlineToolCalls()
	return message, nil
}

func buildOpenAIResponseRequest(model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, stream bool) (openAIResponseRequest, error) {
	request := openAIResponseRequest{
		ServiceTier: options.ServiceTier,
		Model:       model, Input: openAIResponseInput(messages), Stream: stream,
		PromptCacheKey: openAIPromptCacheKey(options.PromptCache),
	}
	if options.DisableTools {
		request.ToolChoice = "none"
		definitions = nil
	}
	for _, definition := range definitions {
		schema, err := toolSchema(definition)
		if err != nil {
			return openAIResponseRequest{}, err
		}
		request.Tools = append(request.Tools, openAIResponseTool{
			Type: "function", Name: definition.Function.Name,
			Description: definition.Function.Description, Parameters: schema,
		})
	}
	if len(options.ResponseFormat) > 0 {
		request.Text = map[string]any{"format": options.ResponseFormat}
	}
	if options.ReasoningEffort != ReasoningEffortAuto {
		request.Reasoning = &openAIResponseReasoning{Effort: options.ReasoningEffort}
	}
	return request, nil
}

func openAIResponseInput(messages []map[string]any) []any {
	input := make([]any, 0, len(messages))
	for _, message := range messages {
		role, _ := message["role"].(string)
		switch role {
		case "tool":
			callID, _ := message["tool_call_id"].(string)
			input = append(input, map[string]any{
				"type": "function_call_output", "call_id": callID, "output": contentText(message["content"]),
			})
		case "assistant":
			if items := responseItemsFromMessage(message); len(items) > 0 {
				for _, item := range items {
					input = append(input, item)
				}
				continue
			}
			if text := contentText(message["content"]); strings.TrimSpace(text) != "" {
				item := map[string]any{"role": "assistant", "content": text}
				if phase, _ := message["phase"].(string); phase != "" {
					item["phase"] = phase
				}
				input = append(input, item)
			}
			for _, call := range messageToolCalls(message) {
				input = append(input, map[string]any{
					"type": "function_call", "call_id": call.ID,
					"name": call.Function.Name, "arguments": call.Function.Arguments,
				})
			}
		case "system", "developer", "user":
			content := openAIResponseContent(message["content"])
			input = append(input, map[string]any{"role": role, "content": content})
		}
	}
	return input
}

func openAIResponseContent(content any) any {
	parts, ok := content.([]any)
	if !ok {
		return content
	}
	converted := make([]any, 0, len(parts))
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		switch partType, _ := part["type"].(string); partType {
		case "text", "input_text":
			converted = append(converted, map[string]any{"type": "input_text", "text": contentText([]any{part})})
		case "image_url", "input_image":
			url := imageURLFromPart(part)
			if url == "" {
				url, _ = part["image_url"].(string)
			}
			if url != "" {
				converted = append(converted, map[string]any{"type": "input_image", "image_url": url})
			}
		}
	}
	return converted
}

func assistantFromOpenAIResponse(response openAIResponseEnvelope) AssistantMessage {
	var content strings.Builder
	message := AssistantMessage{Role: "assistant", Completion: completionFromOpenAIResponse(response), Usage: tokenUsageFromOpenAIResponse(response.Usage)}
	for _, output := range response.Output {
		raw := output.Raw
		if len(raw) == 0 {
			raw, _ = json.Marshal(output)
		}
		message.ResponseItems = append(message.ResponseItems, raw)
		switch output.Type {
		case "message":
			if output.Phase != "" {
				message.Phase = output.Phase
			}
			for _, part := range output.Content {
				if part.Type == "output_text" || part.Type == "text" {
					content.WriteString(part.Text)
				}
			}
		case "function_call":
			message.ToolCalls = append(message.ToolCalls, ToolCall{
				ID: firstNonBlank(output.CallID, output.ID), Type: "function",
				Function: FunctionCall{Name: output.Name, Arguments: output.Arguments},
			})
		}
	}
	message.Content = content.String()
	message.normalizeInlineToolCalls()
	return message
}

func tokenUsageFromOpenAIResponse(usage openAIResponseUsage) TokenUsage {
	total := usage.TotalTokens
	if total == 0 {
		total = tokenCountValue(usage.InputTokens) + tokenCountValue(usage.OutputTokens)
	}
	result := TokenUsage{
		PromptTokens:              tokenCountValue(usage.InputTokens),
		CompletionTokens:          tokenCountValue(usage.OutputTokens),
		PromptTokensAvailable:     usage.InputTokens != nil,
		CompletionTokensAvailable: usage.OutputTokens != nil,
		ReasoningTokens:           usage.OutputTokensDetails.ReasoningTokens,
		TotalTokens:               total,
	}
	if usage.InputTokensDetails != nil {
		result.CachedPromptTokens = usage.InputTokensDetails.CachedTokens
		result.CacheWritePromptTokens = usage.InputTokensDetails.CacheWriteTokens
		result.CacheUsageAvailable = true
	}
	return result
}

func (c *Client) doJSONRequest(ctx context.Context, url string, payload any, stream bool, label string) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, &ProviderError{Category: ProviderErrorRequest, Message: "encode " + label, Cause: err}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, &ProviderError{Category: ProviderErrorRequest, Message: "build " + label, Cause: err}
	}
	request.Header.Set("Content-Type", "application/json")
	if stream {
		request.Header.Set("Accept", "text/event-stream")
	}
	if c.apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	var response *http.Response
	if stream {
		response, err = c.doStreamingRequest(request)
	} else {
		response, err = c.httpClient.Do(request)
	}
	if err != nil {
		return nil, providerTransportError(ctx, err)
	}
	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		return response, nil
	}
	defer response.Body.Close()
	return nil, providerHTTPError(response, readProviderErrorBody(response.Body, response.Status))
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
