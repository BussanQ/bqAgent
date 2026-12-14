package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"bqagent/internal/tools"
	apptrace "bqagent/internal/trace"
)

func (a *Agent) measureRequestTokens(ctx context.Context, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, forceExact bool) requestTokenMeasurement {
	// A protected message (the task snapshot) is part of the request: count it
	// before any usage-based calibration so it is never counted twice.
	if protected := protectedMessages(ctx); len(protected) > 0 {
		messages = append(append([]map[string]any{}, messages...), protected...)
	}
	estimated, source := a.estimateRequestTokens(messages, definitions, options)
	measurement := requestTokenMeasurement{tokens: estimated, source: source}
	trigger := a.contextConfig.CompressionTriggerTokens * a.contextConfig.ExactCountTriggerPercent / 100
	if !forceExact && estimated < trigger {
		return measurement
	}

	counter, ok := a.client.(InputTokenCounter)
	if !ok {
		return measurement
	}
	count, err := counter.CountInputTokens(ctx, a.model, messages, definitions, options)
	if err != nil {
		var disabled errTokenCountEndpointDisabled
		if errors.As(err, &disabled) || !errors.Is(err, ErrInputTokenCountUnsupported) {
			a.logf("[Context] exact token count failed; using %s: %v\n", source, err)
		}
		return measurement
	}
	if count.Tokens <= 0 {
		return measurement
	}
	measurement.tokens = count.Tokens
	measurement.source = "provider"
	measurement.exact = count.Exact
	return measurement
}

func (a *Agent) estimateRequestTokens(messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (int, string) {
	a.contextUsageMu.Lock()
	baseline := a.promptUsage
	a.contextUsageMu.Unlock()
	if baseline.promptTokens > 0 && baseline.model == a.model && baseline.apiType == a.apiType && len(messages) >= len(baseline.messageHashes) &&
		baseline.requestShapeHash == requestShapeHash(definitions, options) && matchesMessagePrefix(messages, baseline.messageHashes) {
		return baseline.promptTokens + estimateMessagesTokens(messages[len(baseline.messageHashes):]), "usage+estimate"
	}
	return estimateVisibleRequestTokens(messages, definitions, options), "estimate"
}

func (a *Agent) rememberServerPromptUsage(messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, promptTokens int) {
	if promptTokens <= 0 {
		return
	}
	a.contextUsageMu.Lock()
	a.promptUsage = promptUsageBaseline{model: a.model, apiType: a.apiType,
		messageHashes:    hashMessages(messages),
		requestShapeHash: requestShapeHash(definitions, options),
		promptTokens:     promptTokens,
	}
	a.contextUsageMu.Unlock()
}

func estimateVisibleRequestTokens(messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) int {
	total := estimateMessagesTokens(messages)
	if len(definitions) > 0 {
		if encoded, err := json.Marshal(definitions); err == nil {
			total += estimateTextTokens(string(encoded))
		}
	}
	if len(options.ResponseFormat) > 0 {
		if encoded, err := json.Marshal(options.ResponseFormat); err == nil {
			total += estimateTextTokens(string(encoded))
		}
	}
	return total
}

func requestShapeHash(definitions []tools.Definition, options ChatCompletionOptions) string {
	return apptrace.HashJSON(struct {
		Definitions    []tools.Definition
		ResponseFormat map[string]any
		Reasoning      ReasoningEffort
		DisableTools   bool
		Tier           string
	}{definitions, options.ResponseFormat, options.ReasoningEffort, options.DisableTools, options.ServiceTier})
}

func hashMessages(messages []map[string]any) []string {
	hashes := make([]string, len(messages))
	for index, message := range messages {
		hashes[index] = apptrace.HashJSON(message)
	}
	return hashes
}

func matchesMessagePrefix(values []map[string]any, prefix []string) bool {
	if len(values) < len(prefix) {
		return false
	}
	for index := range prefix {
		if apptrace.HashJSON(values[index]) != prefix[index] {
			return false
		}
	}
	return true
}

func estimateMessagesTokens(messages []map[string]any) int {
	totalTokens := 0
	for _, message := range messages {
		if items := responseItemsFromMessage(message); len(items) > 0 {
			for _, item := range items {
				totalTokens += estimateTextTokens(string(item)) + 4
			}
			continue
		}
		for _, key := range []string{"role", "tool_call_id"} {
			if text, ok := message[key].(string); ok {
				totalTokens += estimateTextTokens(text)
			}
		}
		totalTokens += estimateContentTokens(message["content"])
		if toolCalls, ok := message["tool_calls"]; ok && toolCalls != nil {
			encoded, err := json.Marshal(toolCalls)
			if err == nil {
				totalTokens += estimateTextTokens(string(encoded))
			}
		}
	}
	return totalTokens
}

func estimateTextTokens(text string) int {
	if text == "" {
		return 0
	}
	return (len(text) + 3) / 4
}

func estimateContentTokens(content any) int {
	switch typed := content.(type) {
	case string:
		if strings.HasPrefix(typed, "data:image/") {
			return estimateDataURIImageTokens(typed)
		}
		return estimateTextTokens(typed)
	case []any:
		total := 0
		for _, part := range typed {
			total += estimateContentTokens(part)
		}
		return total
	case map[string]any:
		total := 0
		for key, value := range typed {
			switch key {
			case "text", "url", "image_url", "source":
				total += estimateContentTokens(value)
			}
		}
		return total
	default:
		return 0
	}
}

func estimateDataURIImageTokens(dataURI string) int {
	comma := strings.IndexByte(dataURI, ',')
	if comma < 0 {
		return 256
	}
	encodedLength := len(dataURI) - comma - 1
	rawBytes := encodedLength * 3 / 4
	return 256 + (rawBytes+1023)/1024
}
