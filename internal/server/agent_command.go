package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"bqagent/internal/extagent"
	"bqagent/internal/subagent"
	apptrace "bqagent/internal/trace"
)

func subagentResult(task *subagent.Task) string {
	var out strings.Builder
	fmt.Fprintf(&out, "%s [%s]\n%s", task.ID, task.Status, task.Result)
	switch task.PatchStatus {
	case "failed":
		fmt.Fprintf(&out, "\n执行已完成，补丁生成失败。工作树已保留在 %s。使用 /agent resume %s 重试生成。\n%s", task.WorktreePath, task.ID, task.Error)
	case "empty":
		out.WriteString("\n执行已完成，没有文件变更。")
	case "applied":
		out.WriteString("\n补丁已应用。")
	default:
		if task.Error != "" {
			fmt.Fprintf(&out, "\n%s", task.Error)
		}
		if task.Status == subagent.StatusCompleted {
			for _, a := range task.Artifacts {
				if a.Kind == "git_diff" && a.Size > 0 {
					fmt.Fprintf(&out, "\n补丁已生成，尚未应用。%s", a.Path)
				}
			}
		}
	}
	return out.String()
}

func (service *Service) handleAgentCommand(ctx context.Context, message, sessionID string, recorder *apptrace.Recorder) (string, bool, error) {
	fields := strings.Fields(strings.TrimSpace(message))
	if len(fields) == 0 || strings.ToLower(fields[0]) != "/agent" {
		return "", false, nil
	}
	if service.subagents == nil {
		return "", true, fmt.Errorf("subagent manager is unavailable")
	}
	if len(fields) < 2 {
		return "", true, fmt.Errorf("usage: /agent spawn|list|status|wait|interrupt|cancel|resume|result|collect|apply|cleanup")
	}
	action := strings.ToLower(fields[1])
	switch action {
	case "spawn":
		if len(fields) < 4 {
			return "", true, fmt.Errorf("usage: /agent spawn <claude|codex|cursor|opencode|pi> [--timeout 30m] [--retries 1] [--include-dirty] -- <task>")
		}
		agentName := extagent.AgentName(strings.ToLower(fields[2]))
		timeout, retries, includeDirty := 30*time.Minute, 1, false
		var promptParts []string
		for i := 3; i < len(fields); i++ {
			switch fields[i] {
			case "--":
				promptParts = append(promptParts, fields[i+1:]...)
				i = len(fields)
			case "--include-dirty":
				includeDirty = true
			case "--timeout":
				if i+1 >= len(fields) {
					return "", true, fmt.Errorf("--timeout requires a value")
				}
				parsed, err := subagent.ParseDuration(fields[i+1], timeout)
				if err != nil {
					return "", true, err
				}
				timeout = parsed
				i++
			case "--retries":
				if i+1 >= len(fields) {
					return "", true, fmt.Errorf("--retries requires a value")
				}
				parsed, err := subagent.ParseInt(fields[i+1], retries)
				if err != nil {
					return "", true, err
				}
				retries = parsed
				i++
			default:
				promptParts = append(promptParts, fields[i])
			}
		}
		turnID, parentRunID := "", ""
		if recorder != nil {
			turnID, parentRunID = recorder.TurnID(), recorder.RunID()
		}
		task, err := service.subagents.Spawn(subagent.SpawnOptions{ParentSessionID: sessionID, ParentTurnID: turnID, ParentRunID: parentRunID, Agent: agentName, Prompt: strings.Join(promptParts, " "), Timeout: timeout, Retries: retries, IncludeDirty: includeDirty})
		if err != nil {
			return "", true, err
		}
		return fmt.Sprintf("subagent queued: %s (%s)", task.ID, task.Agent), true, nil
	case "list":
		var status subagent.Status
		if len(fields) >= 4 && fields[2] == "--status" {
			status = subagent.Status(fields[3])
		}
		tasks, err := service.subagents.List(status)
		if err != nil {
			return "", true, err
		}
		content, _ := json.MarshalIndent(tasks, "", "  ")
		return string(content), true, nil
	case "status", "result":
		if len(fields) < 3 {
			return "", true, fmt.Errorf("task id is required")
		}
		task, err := service.subagents.Status(fields[2])
		if err != nil {
			return "", true, err
		}
		if action == "result" {
			return subagentResult(task), true, nil
		}
		content, _ := json.MarshalIndent(task, "", "  ")
		return string(content), true, nil
	case "wait":
		if len(fields) < 3 {
			return "", true, fmt.Errorf("wait requires a task id or all")
		}
		wait := 30 * time.Second
		if len(fields) >= 5 && fields[3] == "--timeout" {
			parsed, err := time.ParseDuration(fields[4])
			if err != nil {
				return "", true, err
			}
			wait = parsed
		}
		waitCtx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		if fields[2] == "all" {
			tasks, listErr := service.subagents.List("")
			if listErr != nil {
				return "", true, listErr
			}
			completed := make([]subagent.Task, 0, len(tasks))
			for _, item := range tasks {
				if item.ParentSessionID != sessionID {
					continue
				}
				task, waitErr := service.subagents.Wait(waitCtx, item.ID)
				if task != nil {
					completed = append(completed, *task)
				}
				if waitErr != nil && !errors.Is(waitErr, context.DeadlineExceeded) {
					return "", true, waitErr
				}
				if waitCtx.Err() != nil {
					break
				}
			}
			content, _ := json.MarshalIndent(completed, "", "  ")
			return string(content), true, nil
		}
		task, err := service.subagents.Wait(waitCtx, fields[2])
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return "", true, err
		}
		content, _ := json.MarshalIndent(task, "", "  ")
		return string(content), true, nil
	case "interrupt", "cancel", "apply", "cleanup":
		if len(fields) < 3 {
			return "", true, fmt.Errorf("task id is required")
		}
		var err error
		switch action {
		case "interrupt":
			err = service.subagents.Interrupt(fields[2])
		case "cancel":
			err = service.subagents.Cancel(fields[2])
		case "apply":
			err = service.subagents.Apply(fields[2])
		case "cleanup":
			err = service.subagents.Cleanup(fields[2])
		}
		if err != nil {
			return "", true, err
		}
		return action + " completed for " + fields[2], true, nil
	case "resume":
		if len(fields) < 3 {
			return "", true, fmt.Errorf("task id is required")
		}
		followUp := ""
		if len(fields) > 3 {
			start := 3
			if fields[3] == "--" {
				start = 4
			}
			if start < len(fields) {
				followUp = strings.Join(fields[start:], " ")
			}
		}
		task, err := service.subagents.Resume(fields[2], followUp)
		if err != nil {
			return "", true, err
		}
		return "subagent resumed: " + task.ID, true, nil
	case "collect":
		if len(fields) < 3 {
			return "", true, fmt.Errorf("at least one task id is required")
		}
		var blocks []string
		for _, id := range fields[2:] {
			task, err := service.subagents.Status(id)
			if err != nil {
				return "", true, err
			}
			blocks = append(blocks, fmt.Sprintf("## %s [%s]\n%s", task.ID, task.Status, task.Result))
		}
		return strings.Join(blocks, "\n\n"), true, nil
	default:
		return "", true, fmt.Errorf("unknown /agent action %q", action)
	}
}
