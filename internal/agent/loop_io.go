package agent

import (
	"fmt"
	"io"
	"strings"
)

func (a *Agent) recordMessages(messages ...map[string]any) error {
	if a.recorder == nil {
		return nil
	}
	for _, message := range messages {
		if err := a.recorder.RecordMessage(message); err != nil {
			return err
		}
	}
	return nil
}

func duplicateMessages(messages []map[string]any) []map[string]any {
	cloned := make([]map[string]any, len(messages))
	for index, message := range messages {
		copyMessage := make(map[string]any, len(message))
		for key, value := range message {
			copyMessage[key] = value
		}
		cloned[index] = copyMessage
	}
	return cloned
}

func (a *Agent) logf(format string, arguments ...any) {
	if a.logWriter == nil {
		return
	}
	fmt.Fprintf(a.logWriter, format, arguments...)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (a *Agent) writeProgress(text string) {
	if a.progressWriter == nil {
		return
	}
	if strings.TrimSpace(text) == "" {
		return
	}
	_, _ = io.WriteString(a.progressWriter, text+"\n")
}

func (a *Agent) writeStageProgress(text string) {
	if !a.stageConfig.EmitProgress {
		return
	}
	if a.stageConfig.MaxIterations <= 0 && a.stageConfig.Timeout <= 0 && !a.stageConfig.LoopProtection {
		return
	}
	a.writeProgress(text)
}
