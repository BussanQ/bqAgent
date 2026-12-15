package agent

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"bqagent/internal/taskstate"
)

var (
	requirementMarker = regexp.MustCompile(`^(?:[-*+•]\s+\S|[0-9]+\.(?:\s+\S|[^0-9\s])|(?:[0-9]+[)、．]|[（(][0-9]+[）)]|[一二三四五六七八九十]+、)\s*\S)`)
	itemizedRequest   = regexp.MustCompile(`(?i)逐[个项条行一]|每一?[项条行]|\b(?:for each|item by item|one by one)\b`)
	reviewRequest     = regexp.MustCompile(`(?i)^(?:请|帮我|请帮我)?(?:独立|再次|仔细)?(?:复核|验收|审核)|^(?:please )?(?:independently review|review (?:the |my )?(?:final |completed )?(?:delivery|output|result|changes|diff)|double[- ]check|audit)\b`)
	// Require an explicit action. Merely explaining a production command
	// or quoting it in a code block should not escalate an ordinary answer.
	deepReviewRequest  = regexp.MustCompile(`(?i)^(?:请|帮我|请帮我)?(?:(?:深入|深度|全面)(?:复核|审查|审计)|(?:部署|发布|上线)(?:到|至)?生产环境|(?:删除|清空|迁移)生产(?:数据|库))|^(?:please )?(?:(?:perform a )?(?:deep review|full audit)|deploy to production|(?:delete|migrate|drop) (?:the )?production (?:data|database))\b`)
	explanationRequest = regexp.MustCompile(`(?i)^(?:请|帮我|请帮我)?(?:解释|简述|说明一下)|^(?:please )?(?:explain|describe)\b`)
)

type deliveryPlan struct {
	items    []deliveryItem
	effort   ReasoningEffort
	taskOnly bool
	pathOnly bool
}

// Decide once per candidate from the current objective, including steering.
// Explicit acceptance checks take precedence over local shortcuts.
func planDeliveryReview(inputs []string, task *taskstate.State) deliveryPlan {
	plan := deliveryPlan{effort: ReasoningEffortLow}
	var requested []deliveryItem
	for i, input := range inputs {
		for _, line := range requestLines(input) {
			action := line
			if requirementMarker.MatchString(line) {
				plan.items = append(plan.items, requirement(line, i+1))
				action = strings.TrimLeft(line, "- *+•\t0123456789.()（）．、一二三四五六七八九十")
			}
			question := strings.HasSuffix(action, "？") || strings.HasSuffix(action, "?")
			deep := !question && deepReviewRequest.MatchString(action)
			if deep {
				plan.effort = ReasoningEffortMedium
			}
			if itemizedRequest.MatchString(line) || deep || (!question && reviewRequest.MatchString(action)) {
				requested = append(requested, requirement(line, i+1))
			}
		}
	}
	explicit := len(plan.items) > 0 || len(requested) > 0
	if task != nil {
		for _, c := range task.Criteria {
			if !slices.ContainsFunc(plan.items, func(item deliveryItem) bool { return item.Text == c.Description }) {
				item := requirement(c.Description, 1)
				item.AllowDraft = item.AllowDraft && task.IsAnalysis()
				plan.items = append(plan.items, item)
			}
		}
	}
	outputs := deliveryOutputs(inputs)
	if len(plan.items) < 2 && len(outputs) == 0 {
		plan.items = requested
		return plan
	}
	plan.taskOnly = !explicit && len(outputs) == 0 && len(inputs) == 1
	plan.pathOnly = !explicit && len(plan.items) == 0 && len(outputs) == 1 && len(inputs) == 1 &&
		onlyOutputPath(inputs[0], outputs[0].Output)
	plan.items = append(plan.items, outputs...)
	return plan
}

// "Write report.json" has no additional content requirement. "Write report.json
// with the monthly totals" and "Save the transcription to report.json" do.
func onlyOutputPath(request, path string) bool {
	request = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(request), ".。"))
	verb := outputVerb.FindString(request)
	if verb == "" {
		return false
	}
	return strings.Trim(strings.TrimSpace(request[len(verb):]), "`'\"") == path
}

// A local shortcut applies only without explicit acceptance requirements.
// In particular, generated task criteria alone do not establish complexity.
func (p deliveryPlan) locallyVerified(run *runState, task *taskstate.State, r deliveryReview) bool {
	switch {
	case p.pathOnly && r.root != "":
		return r.matchesSavedOutput(run)
	case p.taskOnly && task.IsAnalysis():
		return !run.ledger.hasMutation(run.inputClock) && (directReadPath(r.Request) != "" || explanationRequest.MatchString(strings.TrimSpace(r.Request)))
	case p.taskOnly && task.Status == "completed":
		if len(task.Criteria) > 2 || !run.ledger.singleFileMutation(run.inputClock) || task.Validate() != nil || verifyCompletionEvidence(run, *task) != nil {
			return false
		}
		return slices.ContainsFunc(task.Verification, func(v taskstate.Verification) bool {
			return classifyBash(v.Command) == bashVerify
		})
	}
	return false
}

// A second mutation, including a possibly mutating shell command, makes the
// task ineligible for the simple-edit shortcut. Failed edits can be partial.
func (l *execLedger) singleFileMutation(since uint64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	found := false
	for _, entry := range l.entries {
		if entry.start <= since || !entry.mutating || entry.barrier {
			continue
		}
		if found || !mutatingFileTools[entry.tool] || !entry.success {
			return false
		}
		found = true
	}
	return found
}

// A refactor can span multiple existing files without a user checklist.
// Include only completed edit_file changes in this objective. Scratch writes,
// read-only calls and repeated edits to one file do not trigger this check.
func (r deliveryReview) changedFiles(run *runState) []deliveryItem {
	run.mu.Lock()
	defer run.mu.Unlock()
	var items []deliveryItem
	seen := make(map[string]bool)
	for _, o := range run.delivery.work {
		if o.Tool != "edit_file" || o.Path == "" {
			continue
		}
		path := r.absolute(o.Path)
		if !seen[path] {
			seen[path] = true
			items = append(items, deliveryItem{Text: "Check changes against the request: " + o.Path, Output: o.Path, Input: o.Input})
		}
	}
	if len(items) < 2 {
		return nil
	}
	return items
}

// The ordinary artifact check has already validated the path and format.
// Only a current write matching the actual bytes can discharge a path-only request.
func (r deliveryReview) matchesSavedOutput(run *runState) bool {
	path := r.absolute(r.Items[0].Output)
	name, err := filepath.Rel(r.root, path)
	if err != nil || !filepath.IsLocal(name) {
		return false
	}
	run.mu.Lock()
	var saved string
	if !run.delivery.omitted {
		for _, o := range slices.Backward(run.delivery.work) {
			if mutatingFileTools[o.Tool] && r.absolute(o.Path) == path {
				if o.Tool == "write_file" {
					saved = o.Saved
				}
				break
			}
		}
	}
	run.mu.Unlock()
	if saved == "" {
		return false
	}
	f, err := os.OpenInRoot(r.root, name)
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(len(saved))+1))
	return err == nil && string(data) == saved
}
