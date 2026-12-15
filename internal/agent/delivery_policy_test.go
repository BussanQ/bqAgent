package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bqagent/internal/taskstate"
	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

func TestDeliveryPolicySelectsReviewEffort(t *testing.T) {
	for _, tc := range []struct {
		request string
		effort  ReasoningEffort
	}{
		{"解释这段代码", ReasoningEffortAuto},
		{"解释如何部署到生产环境", ReasoningEffortAuto},
		{"部署到生产环境需要几个步骤？", ReasoningEffortAuto},
		{"1. 深度复核设计方案", ReasoningEffortMedium},
		{"解释以下示例\n> 请深入复核报告\n```\n- one\n- two\n```", ReasoningEffortAuto},
		{"请复核报告中的结论", ReasoningEffortLow},
		{"请逐项检查", ReasoningEffortLow},
		{"请深入复核数据迁移方案", ReasoningEffortMedium},
		{"Deploy to production", ReasoningEffortMedium},
	} {
		t.Run(tc.request, func(t *testing.T) {
			client := &stubClient{responses: []AssistantMessage{
				{Content: "候选答案"},
				{Content: `{"checks":[{"id":1,"pass":false,"gap":"缺少依据"}]}`},
			}}
			app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, ReasoningEffort: ReasoningEffortMax})
			result, err := app.RunTurn(t.Context(), []map[string]any{{"role": "user", "content": tc.request}}, 1)
			if err != nil || client.options[0].ReasoningEffort != ReasoningEffortMax || result.Outcome.Notice != "" && result.Outcome.Status == turn.Completed {
				t.Fatalf("result=%+v options=%+v err=%v", result, client.options, err)
			}
			if tc.effort == ReasoningEffortAuto {
				if len(client.options) != 1 || result.Reply != "候选答案" {
					t.Fatalf("unexpected review: %+v", client.options)
				}
			} else if len(client.options) != 2 || !client.options[1].DisableTools || client.options[1].ReasoningEffort != tc.effort || result.Outcome.Status != turn.BudgetLimited {
				t.Fatalf("result=%+v options=%+v", result, client.options)
			}
		})
	}
}

func TestDeliveryPolicyChecksFileBeforeSkippingReview(t *testing.T) {
	const review = `{"checks":[{"id":1,"pass":true,"basis":"字段存在","source":"work","evidence":["total"]}]}`
	for _, tc := range []struct {
		request, content    string
		wantReview, invalid bool
	}{
		{"Write report.json.", `{"total":2}`, false, false},
		{"生成 `report.json`。", `{"total":2}`, false, false},
		{"Write report.json with the monthly total.", `{"total":2}`, true, false},
		{"Write report.json.", "{", false, true},
	} {
		t.Run(tc.request, func(t *testing.T) {
			root := t.TempDir()
			write := investigationTestCall("write_file", map[string]any{"path": "./report.json", "content": tc.content})
			write.ID = "write-report"
			client := &stubClient{responses: []AssistantMessage{{ToolCalls: []ToolCall{write}}, {Content: "done"}, {Content: review}}}
			app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, WorkspaceRoot: root})
			result, err := app.RunTurn(t.Context(), []map[string]any{{"role": "user", "content": tc.request}}, 2)
			if err != nil || (len(client.options) == 3) != tc.wantReview || result.Outcome.Notice != "" && !tc.invalid {
				t.Fatalf("outcome=%+v options=%+v err=%v", result.Outcome, client.options, err)
			}
			if tc.invalid {
				if result.Outcome.Status != turn.BudgetLimited || !strings.Contains(result.Reply, "invalid JSON") {
					t.Fatalf("invalid artifact accepted: %+v", result)
				}
			} else if result.Reply != "done" || result.Outcome.Status != turn.Completed {
				t.Fatalf("valid artifact rejected: %+v", result)
			}
		})
	}
}

func TestDeliveryPolicyDoesNotTrustExistingOrChangedFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	run := &runState{latestUser: "Write existing.txt."}
	plan := planDeliveryReview(run.deliveryInputs(), nil)
	r := deliveryReview{root: root, Items: plan.items}
	for _, saved := range []string{"", "new", "old"} {
		if saved != "" {
			run.recordDeliveryObservation("write_file", map[string]any{"path": "existing.txt", "content": saved}, "saved", nil, 1024)
		}
		if plan.locallyVerified(run, nil, r) != (saved == "old") {
			t.Errorf("saved=%q", saved)
		}
	}
	if planDeliveryReview([]string{run.latestUser, "保留每行的缩进"}, nil).pathOnly {
		t.Fatal("correction lost")
	}
}

func TestDeliveryPolicySimpleEditRequiresCurrentExecution(t *testing.T) {
	const cmd = "go test ./pkg -run TestFlag"
	task := completedWith(taskstate.Verification{Command: cmd, Status: "passed", Details: "ok"})
	task.Criteria = append(task.Criteria, taskstate.Criterion{Description: "test passed", Done: true, Evidence: "ok"})
	run := &runState{latestUser: "修改默认开关", taskUpdated: true}
	app := NewWithOptions(&stubClient{}, "test", Options{DeliveryReviewEnabled: true, Functions: map[string]tools.Function{
		"edit_file": func(context.Context, map[string]any) (string, error) { return "saved", nil },
		"bash":      func(context.Context, map[string]any) (string, error) { return "ok", nil },
	}})
	app.task = &task
	ctx := context.WithValue(t.Context(), runStateKey{}, run)
	plan := planDeliveryReview(run.deliveryInputs(), &task)
	app.runRegularToolCall(ctx, editCall("one"))
	if plan.locallyVerified(run, &task, deliveryReview{}) {
		t.Fatal("accepted model-authored evidence")
	}
	app.runRegularToolCall(ctx, bashCall("test", cmd))
	if !plan.locallyVerified(run, &task, deliveryReview{}) {
		t.Fatal("did not recognize executed verification")
	}
	if gap, err := app.reviewDelivery(ctx, "已修复"); err != nil || gap != "" {
		t.Fatalf("unexpected review gap=%s err=%v", gap, err)
	}
	explicit := planDeliveryReview([]string{"- 修改默认开关\n- 验证默认值"}, &task)
	if explicit.locallyVerified(run, &task, deliveryReview{}) {
		t.Fatal("skipped explicit acceptance requirements")
	}
	run.ledger.barrier()
	if plan.locallyVerified(run, &task, deliveryReview{}) {
		t.Fatal("accepted stale verification")
	}
	app.runRegularToolCall(ctx, editCall("two"))
	app.runRegularToolCall(ctx, bashCall("test-again", cmd))
	if plan.locallyVerified(run, &task, deliveryReview{}) {
		t.Fatal("multiple edits treated as a single change")
	}
}

func TestDeliveryPolicyReusesOnlyUnchangedRejections(t *testing.T) {
	const rejected = `{"checks":[{"id":1,"pass":false,"gap":"缺少统计依据"}]}`
	const accepted = `{"checks":[{"id":1,"pass":true,"basis":"已核对","evidence":["销量 20"]}]}`
	client := &stubClient{responses: []AssistantMessage{{Content: rejected}, {Content: accepted}}}
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true})
	run := &runState{latestUser: "请逐项核对销量"}
	ctx := context.WithValue(t.Context(), runStateKey{}, run)
	first, err := app.reviewDelivery(ctx, "销量 20")
	if err != nil || first == "" {
		t.Fatalf("gap=%q err=%v", first, err)
	}
	second, err := app.reviewDelivery(ctx, "销量 20")
	if err != nil || second != first || run.reviewFailures != 2 || len(client.messages) != 1 {
		t.Fatalf("gap=%q failures=%d requests=%d err=%v", second, run.reviewFailures, len(client.messages), err)
	}
	run.recordDeliveryObservation("read_file", nil, "销量 20", nil, 1024)
	gap, err := app.reviewDelivery(ctx, "销量 20")
	if err != nil || gap != "" || run.reviewFailures != 0 || len(client.messages) != 2 {
		t.Fatalf("gap=%q failures=%d requests=%d err=%v", gap, run.reviewFailures, len(client.messages), err)
	}
}

func TestDeliveryPolicyAnalysisRespectsExplicitChecks(t *testing.T) {
	task := &taskstate.State{Kind: taskstate.KindAnalysis, Criteria: []taskstate.Criterion{{Description: "找到定义"}, {Description: "说明调用方"}}}
	for _, tc := range []struct {
		request string
		skip    bool
	}{
		{"读取 main.go", true},
		{"解释这个函数的用途", true},
		{"解释以下代码，逐项核对每个分支", false},
		{"请深入复核实现", false},
		{"继续", false},
	} {
		plan := planDeliveryReview([]string{tc.request}, task)
		if got := plan.locallyVerified(&runState{}, task, deliveryReview{Request: tc.request}); got != tc.skip {
			t.Errorf("request=%q skip=%v want=%v", tc.request, got, tc.skip)
		}
	}
}

func TestDeliveryPolicyReviewsDistinctEditedFiles(t *testing.T) {
	client := &stubClient{responses: []AssistantMessage{{Content: `{"checks":[{"id":1,"pass":true,"basis":"接口","source":"work","evidence":["NewAPI"]},{"id":2,"pass":true,"basis":"调用方","source":"work","evidence":["useAPI"]}]}`}}}
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, WorkspaceRoot: t.TempDir()})
	run := &runState{latestUser: "重构接口"}
	ctx := context.WithValue(t.Context(), runStateKey{}, run)
	for _, path := range []string{"api.go", "./api.go"} {
		run.recordDeliveryObservation("edit_file", map[string]any{"path": path, "new_string": "NewAPI"}, "saved", nil, 1024)
	}
	run.recordDeliveryObservation("write_file", map[string]any{"path": "scratch.txt", "content": "temp"}, "saved", nil, 1024)
	if gap, err := app.reviewDelivery(ctx, "已完成"); err != nil || gap != "" || len(client.options) != 0 {
		t.Fatalf("single file gap=%q err=%v calls=%d", gap, err, len(client.options))
	}
	run.recordDeliveryObservation("edit_file", map[string]any{"path": "caller.go", "new_string": "useAPI"}, "saved", nil, 1024)
	if gap, err := app.reviewDelivery(ctx, "已完成"); err != nil || gap != "" || len(client.options) != 1 || client.options[0].ReasoningEffort != ReasoningEffortLow {
		t.Fatalf("two files gap=%q err=%v calls=%d", gap, err, len(client.options))
	}
}

func TestDeliveryPolicyUnchangedRejectionStillStops(t *testing.T) {
	client := &stubClient{responses: []AssistantMessage{
		{Content: "原样返回"},
		{Content: `{"checks":[{"id":1,"pass":false,"gap":"仅供内部修正"}]}`},
		{Content: "原样返回"},
	}}
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Stage: StageConfig{RepeatedFailureLimit: 2}})
	result, err := app.RunTurn(t.Context(), []map[string]any{{"role": "user", "content": "逐项核对结果"}}, 8)
	if err != nil || result.Outcome.Reason != "delivery_review_limit" || len(client.options) != 3 || strings.Contains(result.Reply+buildSummaryInput(result.Messages), "仅供内部修正") {
		t.Fatalf("result=%+v calls=%d err=%v", result, len(client.options), err)
	}
}
