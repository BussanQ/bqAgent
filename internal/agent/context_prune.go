package agent

import (
	"strings"
)

func pruneMessagesToBudget(messages []map[string]any, config ContextConfig) []map[string]any {
	if len(messages) <= 1 {
		return messages
	}

	systemEnd := leadingPromptMessageCount(messages)
	if systemEnd >= len(messages) {
		return messages
	}

	start := safeTailStart(messages, config.KeepLastTurns)
	if start < systemEnd {
		start = systemEnd
	}

	pruned := append([]map[string]any{}, messages[:systemEnd]...)
	pruned = append(pruned, messages[start:]...)
	return pruned
}

func latestUserMessageIndex(messages []map[string]any) int {
	for index := len(messages) - 1; index >= 0; index-- {
		if isUserInputMessage(messages[index]) {
			return index
		}
	}
	return -1
}

// hardPruneMessagesToBudget keeps the prompt and latest input even when they
// exceed the soft target. The checked request builder enforces the hard limit.
// Tool calls and their results are kept or dropped together.
func hardPruneMessagesToBudget(messages []map[string]any, targetTokens int) []map[string]any {
	if targetTokens <= 0 || len(messages) == 0 {
		return messages
	}
	// Costs belong to this immutable, normalized slice only. Clipped rows
	// get fresh estimates. Never reuse costs across changed inputs or turns.
	costs := make([]int, len(messages)+1)
	for i := range messages {
		costs[i+1] = costs[i] + estimateMessagesTokens(messages[i:i+1])
	}
	if costs[len(messages)] <= targetTokens {
		return messages
	}

	protectedEnd := 0
	result := make([]map[string]any, 0, len(messages))
	remaining := targetTokens
	latestUserIndex := latestUserMessageIndex(messages)
	var reservedUser []map[string]any
	reservedUserTokens := 0
	if latestUserIndex >= 0 {
		userBudget := targetTokens * 3 / 4
		if userBudget < 1 {
			userBudget = 1
		}
		original := messages[latestUserIndex : latestUserIndex+1]
		// Explicit file tasks keep the original request, including format and
		// constraints in the middle that neither truncation nor a summary preserves.
		if len(requestedOutputPaths(contentText(original[0]["content"]))) > 0 {
			reservedUser = duplicateMessages(original)
		} else {
			reservedUser = truncateMessageGroupToBudget(original, userBudget)
		}
		if len(reservedUser) == 0 {
			// A tiny target must never erase the task. Let the caller reject an
			// impossible hard limit instead of silently sending only instructions.
			reservedUser = duplicateMessages(messages[latestUserIndex : latestUserIndex+1])
		}
		reservedUserTokens = estimateMessagesTokens(reservedUser)
	}
	protectedEnd = leadingPromptMessageCount(messages)
	if protectedEnd > 0 {
		result = append(result, messages[:protectedEnd]...)
		remaining -= costs[protectedEnd]
	}
	if protectedEnd < len(messages) {
		if content, _ := messages[protectedEnd]["content"].(string); strings.HasPrefix(content, EarlierConversationSummaryPrefix) {
			summaryBudget := remaining - reservedUserTokens
			if summaryBudget > 0 {
				clippedSummary := truncateMessageGroupToBudget(messages[protectedEnd:protectedEnd+1], summaryBudget)
				result = append(result, clippedSummary...)
				remaining -= estimateMessagesTokens(clippedSummary)
			}
			protectedEnd++
		}
	}
	if remaining < reservedUserTokens || remaining <= 0 || protectedEnd >= len(messages) {
		return append(result, reservedUser...)
	}

	groups := messageTailGroups(messages, protectedEnd)
	selected := make([]messageGroup, 0, len(groups))
	latestUserGroup := -1
	for index, group := range groups {
		if group.start == latestUserIndex {
			latestUserGroup = index
			break
		}
	}
	for index := len(groups) - 1; index >= 0; index-- {
		group := groups[index]
		groupMessages := group.messages
		if index == latestUserGroup && len(reservedUser) > 0 {
			groupMessages = reservedUser
		}
		available := remaining
		if latestUserGroup >= 0 && index > latestUserGroup {
			available -= reservedUserTokens
		}
		if available <= 0 {
			continue
		}
		cost := costs[group.start+len(group.messages)] - costs[group.start]
		if index == latestUserGroup && len(reservedUser) > 0 {
			cost = reservedUserTokens
		}
		if cost > available {
			if index > latestUserGroup || (latestUserGroup < 0 && len(selected) == 0) {
				clipped := truncateMessageGroupToBudget(groupMessages, available)
				if len(clipped) > 0 {
					selected = append(selected, messageGroup{start: group.start, messages: clipped})
					remaining -= estimateMessagesTokens(clipped)
				}
				continue
			}
			break
		}
		selected = append(selected, messageGroup{start: group.start, messages: groupMessages})
		remaining -= cost
	}
	for index := len(selected) - 1; index >= 0; index-- {
		result = append(result, selected[index].messages...)
	}
	return result
}

type messageGroup struct {
	start    int
	messages []map[string]any
}

func messageTailGroups(messages []map[string]any, start int) []messageGroup {
	groups := make([]messageGroup, 0, len(messages)-start)
	for index := start; index < len(messages); {
		end := index + 1
		role, _ := messages[index]["role"].(string)
		if role == "assistant" && len(extractToolCallsFromMessageMap(messages[index])) > 0 {
			for end < len(messages) {
				nextRole, _ := messages[end]["role"].(string)
				if nextRole != "tool" {
					break
				}
				end++
			}
			// Images read by the batch belong to it; keep them together.
			if end < len(messages) && IsToolImagesMessage(messages[end]) {
				end++
			}
		}
		groups = append(groups, messageGroup{start: index, messages: messages[index:end]})
		index = end
	}
	return groups
}

func truncateMessageGroupToBudget(group []map[string]any, budgetTokens int) []map[string]any {
	cloned := duplicateMessages(group)
	for _, message := range cloned {
		if parts, ok := message["content"].([]any); ok {
			message["content"] = cloneContentParts(parts)
		}
	}
	if budgetTokens <= 0 {
		return nil
	}
	for estimateMessagesTokens(cloned) > budgetTokens {
		if dropOldestImagePart(cloned) {
			continue
		}
		var largestContainer map[string]any
		largestKey, largestContent := "", ""
		for _, message := range cloned {
			if len(responseItemsFromMessage(message)) > 0 {
				continue
			}
			if content, ok := message["content"].(string); ok && len(content) > len(largestContent) {
				largestContainer, largestKey, largestContent = message, "content", content
			}
			if parts, ok := message["content"].([]any); ok {
				for _, raw := range parts {
					part, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					if text, ok := part["text"].(string); ok && len(text) > len(largestContent) {
						largestContainer, largestKey, largestContent = part, "text", text
					}
				}
			}
		}
		if largestContainer == nil || len(largestContent) <= 16 {
			break
		}
		maxChars := len(largestContent) / 2
		if maxChars < 16 {
			maxChars = 16
		}
		largestContainer[largestKey] = truncateTextMiddle(largestContent, maxChars)
	}
	// Native Responses items are indivisible: clipping only their display text
	// would leave the actual replay payload oversized. Drop the whole group,
	// including paired tool outputs, if it cannot fit.
	if estimateMessagesTokens(cloned) > budgetTokens {
		return nil
	}
	return cloned
}
