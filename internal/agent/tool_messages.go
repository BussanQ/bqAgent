package agent

import (
	"encoding/base64"

	"bqagent/internal/tools"
)

func (a *Agent) appendToolImages(messages []map[string]any, images []tools.ToolImage) ([]map[string]any, error) {
	if len(images) == 0 {
		return messages, nil
	}
	parts := make([]any, 0, len(images)*2)
	for _, image := range images {
		parts = append(parts,
			map[string]any{"type": "text", "text": "Image from read_file: " + image.Path},
			map[string]any{"type": "image_url", "image_url": map[string]any{
				"url": "data:" + image.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(image.Data),
			}},
		)
	}
	message := map[string]any{"role": "user", "content": parts, ToolImagesMessageKey: true}
	messages = append(messages, message)
	return messages, a.recordMessages(message)
}

// ToolImagesMessageKey marks the user message appendToolImages adds. It is not
// user input: history views hide it, context pruning keeps it with its tool
// batch, and it is stripped before requests are sent.
const ToolImagesMessageKey = "tool_images"

// IsToolImagesMessage reports whether message carries tool-read images rather
// than user input.
func IsToolImagesMessage(message map[string]any) bool {
	marked, _ := message[ToolImagesMessageKey].(bool)
	return marked
}

// isUserInputMessage reports whether message is a real user turn.
func isUserInputMessage(message map[string]any) bool {
	role, _ := message["role"].(string)
	return role == "user" && !IsToolImagesMessage(message)
}

func (a *Agent) appendToolMessage(messages []map[string]any, toolCallID, content string) ([]map[string]any, error) {
	toolMessage := map[string]any{
		"role":         "tool",
		"tool_call_id": toolCallID,
		"content":      content,
	}
	messages = append(messages, toolMessage)
	if err := a.recordMessages(toolMessage); err != nil {
		return messages, err
	}
	return messages, nil
}
