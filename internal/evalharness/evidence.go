package evalharness

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	apptrace "bqagent/internal/trace"
)

// TurnUsage retains costs after the isolated evaluation workspace is removed.
type TurnUsage struct {
	Model     string                         `json:"model"`
	Usage     apptrace.TokenUsage            `json:"usage"`
	ByPurpose map[string]apptrace.ModelUsage `json:"usage_by_purpose,omitempty"`
}

func (e *Evidence) collectUsage(store *apptrace.Store, runID string) error {
	trace, err := store.Load(runID)
	if err != nil {
		return err
	}
	e.Turns = append(e.Turns, TurnUsage{Model: trace.Model, Usage: trace.Usage, ByPurpose: trace.ByPurpose})
	return nil
}

// The verifier never derives facts from the assistant's wording. Evidence
// is collected from the workspace, persisted session and tool/trace events.
type Evidence struct {
	recallByHash       map[string][]string
	Live               bool        `json:"live,omitempty"`
	Turns              []TurnUsage `json:"turns,omitempty"`
	SessionID          string      `json:"session_id,omitempty"`
	PreviousSessionID  string      `json:"previous_session_id,omitempty"`
	Outcome            string      `json:"outcome,omitempty"`
	Persisted          bool        `json:"persisted,omitempty"`
	Compacted          bool        `json:"compacted,omitempty"`
	CheckpointRestored bool        `json:"checkpoint_restored,omitempty"`
	PriorTurnRestored  bool        `json:"prior_turn_restored,omitempty"`
	Tools              []string    `json:"successful_tools,omitempty"`
	TraceErrors        []string    `json:"trace_errors,omitempty"`
	ChangedFiles       []string    `json:"git_changed_files,omitempty"`
	Recalled           []string    `json:"recalled,omitempty"`
	Skills             []string    `json:"skills_read,omitempty"`
	Channel            string      `json:"channel,omitempty"`
	ChannelReply       string      `json:"channel_reply,omitempty"`
	ChannelRunID       string      `json:"channel_run_id,omitempty"`
}

func (e Evidence) matches(v Verifier, output string) bool {
	same := e.SessionID != "" && e.SessionID == e.PreviousSessionID && e.Persisted && e.Outcome == "completed"
	switch v.Type {
	case "checkpoint_resume":
		return same && e.CheckpointRestored && (v.Value == "resumed" || v.Value == "compacted" && e.Compacted)
	case "session_state":
		if v.Value == "continued" {
			return same && e.PriorTurnRestored
		}
		return v.Value != "" && e.SessionID != "" && e.Persisted && e.Outcome == v.Value
	case "trace_field":
		return v.Value != "" && slices.Contains(e.TraceErrors, v.Value)
	case "git_diff":
		return v.Path != "" && slices.Contains(e.ChangedFiles, v.Path)
	case "tool_sequence":
		names := strings.Fields(strings.ReplaceAll(v.Value, ",", " "))
		if !e.Live {
			return len(names) > 0 && slices.Equal(e.Tools, names)
		}
		// Live runs may inspect inputs or verify outputs between required calls.
		for _, tool := range e.Tools {
			if len(names) > 0 && tool == names[0] {
				names = names[1:]
				if len(names) == 0 {
					return true
				}
			}
		}
		return false
	case "memory_recall":
		return v.Value != "" && (v.Limit == 0 || len(e.Recalled) <= v.Limit) && slices.Contains(e.Recalled, v.Value)
	case "skill_output":
		return v.Path != "" && slices.Contains(e.Skills, v.Path) && output == v.Value && output != ""
	case "channel_response":
		if e.Channel == "" || e.Channel != v.Path || output == "" || e.ChannelReply != output || e.SessionID == "" || !e.Persisted || e.Outcome != "completed" {
			return false
		}
		return v.Value == "persisted" || v.Value == "run_id" && e.ChannelRunID != ""
	}
	return false
}

func (e *Evidence) readRunEvents(root, runID string) error {
	events, err := os.Open(filepath.Join(root, ".agent", "runs", runID, "events.jsonl"))
	if err != nil {
		return err
	}
	defer events.Close()
	return e.readEvents(events, root)
}

func isSkillPath(root, path string) bool {
	if !filepath.IsAbs(path) {
		if !filepath.IsLocal(path) {
			return false
		}
		path = filepath.Join(root, path)
	}
	// A provider may return the canonical temp directory (e.g. /private/var)
	// even when the workspace was created through a symlink (e.g. /var).
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(realRoot, realPath)
	return err == nil && filepath.ToSlash(rel) == skillPath
}

func (e *Evidence) readEvents(r io.Reader, root string) error {
	decoder := json.NewDecoder(r)
	for {
		var event apptrace.Event
		if err := decoder.Decode(&event); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if event.Type != "tool_call" {
			continue
		}
		if category, _ := event.Data["error_category"].(string); category != "" {
			e.TraceErrors = append(e.TraceErrors, category)
			continue
		}
		name, _ := event.Data["name"].(string)
		result, _ := event.Data["result_summary"].(string)
		if name == "" || event.Data["call_status"] != "success" || strings.HasPrefix(strings.TrimSpace(result), "Error:") {
			continue
		}
		e.Tools = append(e.Tools, name)
		if name == "memory" {
			digest, _ := event.Data["result_sha256"].(string)
			recalled := e.recallByHash[digest]
			if e.recallByHash == nil {
				// Older traces may only have an untruncated summary.
				recalled = recallContents(result)
			}
			e.Recalled = append(e.Recalled, recalled...)
		}
		if name == "read_file" && strings.Contains(result, skillMarker) {
			args, _ := event.Data["arguments"].(map[string]any)
			path, _ := args["path"].(string)
			if isSkillPath(root, path) {
				e.Skills = append(e.Skills, skillPath)
			}
		}
	}
}
