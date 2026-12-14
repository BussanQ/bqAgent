package server

import (
	"fmt"
	"strings"

	"bqagent/internal/session"
)

func (service *Service) handleFeedbackCommand(message string, savedSession *session.Session) (string, bool, error) {
	fields := strings.Fields(strings.TrimSpace(message))
	if len(fields) == 0 || strings.ToLower(fields[0]) != "/feedback" {
		return "", false, nil
	}
	if service.traceStore == nil {
		return "", true, fmt.Errorf("run trace is disabled; set RUN_TRACE_ENABLED=true to enable feedback")
	}
	if savedSession == nil {
		return "", true, fmt.Errorf("feedback requires a session or explicit run id")
	}
	runID := savedSession.Meta().LastRunID
	index := 1
	if len(fields) > 2 && fields[1] != "up" && fields[1] != "down" {
		runID = fields[1]
		index = 2
	}
	if runID == "" || len(fields) <= index {
		return "", true, fmt.Errorf("usage: /feedback [run-id] up|down [comment]")
	}
	rating := strings.ToLower(fields[index])
	comment := ""
	if len(fields) > index+1 {
		comment = strings.Join(fields[index+1:], " ")
	}
	feedback, err := service.traceStore.AddFeedback(runID, rating, comment, "command")
	if err != nil {
		return "", true, err
	}
	return fmt.Sprintf("feedback recorded for %s: %s", feedback.RunID, feedback.Rating), true, nil
}
