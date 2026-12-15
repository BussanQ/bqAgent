package agent

import (
	"path/filepath"
	"slices"
	"strings"

	"bqagent/internal/tools"
)

// This scope lives for one objective, including steering and context
// compaction. Authorization and verification freshness use the separate ledger.
type deliveryScope struct {
	// Only rejections are reusable, and only within this objective.
	rejectedInput [32]byte
	feedback      string
	previous      []string
	hasTask       bool
	work          []deliveryObservation
	workBytes     int
	omitted       bool
}

// Only result and saved content can substantiate a claim. Arguments such as a
// command or a path help interpret the observation but do not prove its outcome.
type deliveryObservation struct {
	Tool    string `json:"tool"`
	Input   int    `json:"input"`
	Path    string `json:"path,omitempty"`
	Command string `json:"command,omitempty"`
	Result  string `json:"result,omitempty"`
	Saved   string `json:"saved,omitempty"`
	// Only the review snapshot may carry additional non-contiguous text
	// from the same result (or saved content for a write).
	Excerpts []string `json:"additional_excerpts,omitempty"`
}

func (o deliveryObservation) size() int {
	return len(o.Result) + len(o.Saved) + len(o.Path) + len(o.Command) + len(o.Tool)
}

// Capture real executions before transcript trimming or recovery prompts.
// Bound retained bytes independently of transcript compaction.
func (s *runState) recordDeliveryObservation(tool string, args map[string]any, result string, job *tools.BashJobStatus, limit int) {
	if tool == "task_update" || tool == "task_scope" {
		return
	}
	o := deliveryObservation{Tool: tool, Result: result}
	o.Path, _ = args["path"].(string)
	switch tool {
	case "write_file":
		o.Saved, _ = args["content"].(string)
	case "edit_file":
		o.Saved, _ = args["new_string"].(string)
	case "bash", "bash_wait", "bash_kill":
		o.Command, _ = args["command"].(string)
		if job != nil {
			if job.Status != tools.BashJobStatusCompleted || job.ExitCode == nil || *job.ExitCode != 0 {
				return
			}
			o.Command, o.Result = job.Command, job.Output
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	scope := &s.delivery
	o.Input = len(scope.previous) + 1
	size := o.size()
	if size > limit {
		scope.omitted = true
		return
	}
	for scope.workBytes+size > limit {
		scope.workBytes -= scope.work[0].size()
		scope.work[0] = deliveryObservation{}
		scope.work = scope.work[1:]
		scope.omitted = true
	}
	scope.work = append(scope.work, o)
	scope.workBytes += size
}

func (s *runState) deliveryInputs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append(append([]string(nil), s.delivery.previous...), s.latestUser)
}

func (r deliveryReview) absolute(p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(r.root, p)
}

func (r deliveryReview) workSupports(quote, output string) bool {
	contains := func(text string) bool { return strings.Contains(normalizeSpace(text), quote) }
	for _, o := range slices.Backward(r.Work) {
		if output != "" && o.Path != "" && r.absolute(o.Path) != r.absolute(output) {
			continue
		}
		if o.Tool == "write_file" || o.Tool == "edit_file" {
			// A write receipt doesn't establish content. Only the latest
			// change to this file (or a subsequent read) can attest to it.
			if output != "" && o.Path != "" {
				return contains(o.Saved) || slices.ContainsFunc(o.Excerpts, contains)
			}
			continue
		}
		if contains(o.Result) || slices.ContainsFunc(o.Excerpts, contains) {
			return true
		}
	}
	return false
}
