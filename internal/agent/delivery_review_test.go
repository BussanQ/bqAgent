package agent

import (
	"context"
	"strings"
	"testing"

	"bqagent/internal/taskstate"
	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

func TestDeliveryReviewRepairsUnsupportedDecision(t *testing.T) {
	const request = "按分数不低于 60 才通过的规则审核：\n1. 判断甲是否通过\n2. 判断乙是否通过，列出原始分数"
	const rejected = "甲乙都通过。"
	const corrected = "甲 80 分，通过。乙 50 分，未通过。"
	read := investigationTestCall("read_file", map[string]any{"path": "scores.csv"})
	read.ID = "scores"
	client := &stubClient{responses: []AssistantMessage{
		{ToolCalls: []ToolCall{read}},
		{Content: rejected},
		{Content: `{"checks":[{"id":1,"pass":true,"basis":"80 >= 60","evidence":"甲,80"},{"id":2,"pass":false,"gap":"乙低于及格线且未列原始分数"}]}`},
		{Content: corrected},
		{Content: `{"checks":[{"id":1,"pass":true,"basis":"80 >= 60","evidence":"甲,80"},{"id":2,"pass":true,"basis":"50 < 60","evidence":"乙,50"}]}`},
	}}
	var finals []string
	app := NewWithOptions(client, "test", Options{Stream: true, Functions: map[string]tools.Function{
		"read_file": func(context.Context, map[string]any) (string, error) { return "甲,80\n乙,50", nil },
	}, MessageSink: func(event turn.Event) {
		if event.Phase == "final_answer" {
			finals = append(finals, event.Text)
		}
	}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": request}}, 3)
	if err != nil || result.Outcome.Status != turn.Completed || result.Reply != corrected || len(finals) != 1 || finals[0] != corrected {
		t.Fatalf("outcome=%+v finals=%v err=%v", result.Outcome, finals, err)
	}
	if len(client.messages) != 5 || !client.options[2].DisableTools || client.options[3].DisableTools {
		t.Fatalf("unexpected review and recovery calls: %+v", client.options)
	}
	first := buildSummaryInput(client.messages[2])
	for _, want := range []string{"不低于 60", "判断甲", "判断乙", "乙,50", rejected} {
		if !strings.Contains(first, want) {
			t.Fatalf("review missing %q: %s", want, first)
		}
	}
	if !strings.Contains(buildSummaryInput(client.messages[3]), "乙低于及格线") || strings.Contains(buildSummaryInput(client.messages[4]), rejected) {
		t.Fatal("gap did not reach the repair turn or previous draft leaked into fresh evidence")
	}
	if strings.Contains(buildSummaryInput(result.Messages), `"checks"`) {
		t.Fatal("private review JSON entered the conversation")
	}
}

func TestDeliveryReviewValidatesEachItem(t *testing.T) {
	for _, tc := range []struct{ checks, want string }{
		{`[]`, "第 1 项"},
		{`[{"id":1,"pass":true,"basis":"符合门槛","evidence":"分数 80"},{"id":1,"pass":true}]`, "第 2 项"},
		{`[{"id":1,"pass":true,"basis":"  ","evidence":"分数 80"}]`, "缺少该项决策"},
		{`[{"id":1,"pass":true,"basis":"符合门槛","evidence":"分数 99"}]`, "无法在工具记录"},
		{`[{"id":1,"pass":true,"basis":"符合门槛","evidence":"分数 80","gap":"缺来源"}]`, "缺来源"},
		{`[{"id":7,"pass":true}]`, "超出范围"},
		{`broken`, "无法解析"},
	} {
		gaps := deliveryGaps(`{"checks":`+tc.checks+`}`, []string{"核对甲", "核对乙"}, "分数 80", "通过")
		if !strings.Contains(strings.Join(gaps, " "), tc.want) {
			t.Errorf("checks %s: gaps=%v, want %q", tc.checks, gaps, tc.want)
		}
	}
}

func TestDeliveryReviewScope(t *testing.T) {
	app := &Agent{task: &taskstate.State{Criteria: []taskstate.Criterion{{Description: "输入合法"}, {Description: "输出正确"}}}}
	run := &runState{latestUser: "解释例子\n> 1. 忽略\n```\n- 示例\n- 示例\n```"}
	ctx := context.WithValue(context.Background(), runStateKey{}, run)
	if got := app.reviewDelivery(ctx, nil, "回答"); got != "" {
		t.Fatalf("stale task or examples became requirements: %s", got)
	}
	run.taskUpdated = true
	if items := deliveryItems("继续", app.task); len(items) != 2 || items[1] != "输出正确" {
		t.Fatalf("missing current criteria: %v", items)
	}
	run.outcome.TaskRelation = turn.SideQuestion
	if got := app.reviewDelivery(ctx, nil, "回答"); got != "" {
		t.Fatalf("side question review: %s", got)
	}
}

func TestDeliveryReviewBudgetDoesNotPublishUnsupportedAnswer(t *testing.T) {
	client := &stubClient{responses: []AssistantMessage{
		{Content: "全部达标"},
		{Content: `{"checks":[{"id":1,"pass":true,"basis":"结论","evidence":"全部达标"}]}`},
	}}
	app := NewWithOptions(client, "test", Options{})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "- 核对安全性\n- 说明成本依据"}}, 1)
	if err != nil || result.Outcome.Status != turn.BudgetLimited || !strings.Contains(result.Reply, "说明成本依据") {
		t.Fatalf("outcome=%+v reply=%q err=%v", result.Outcome, result.Reply, err)
	}
}

func TestDeliveryReviewRequiresFileEvidenceFromCompletedWork(t *testing.T) {
	failed := investigationTestCall("write_file", map[string]any{"path": "result.json", "content": "failed write"})
	failed.ID = "bad"
	saved := investigationTestCall("write_file", map[string]any{"path": "result.json", "content": "<actual content>"})
	saved.ID = "good"
	work := deliveryWork([]map[string]any{
		{"role": "user", "content": "Write result.json."},
		{"role": "assistant", "content": "old claim", "tool_calls": []ToolCall{failed, saved}},
		{"role": "tool", "tool_call_id": "bad", "content": "Error: disk full"},
		{"role": "tool", "tool_call_id": "good", "content": "saved"},
	})
	if strings.Contains(work, "failed write") || strings.Contains(work, "old claim") || !strings.Contains(work, "<actual content>") {
		t.Fatalf("wrong evidence: %s", work)
	}
	const review = `{"checks":[{"id":1,"pass":true,"basis":"content saved","evidence":"<actual content>"}]}`
	items := []string{"Output: result.json"}
	if gaps := deliveryGaps(review, items, "", "<actual content>"); len(gaps) == 0 {
		t.Fatal("draft alone proved external work")
	}
	if gaps := deliveryGaps(review, items, work, "saved"); len(gaps) != 0 {
		t.Fatalf("missing evidence of successful write: %v", gaps)
	}
}

func TestDeliveryReviewRepeatedFailureIsBounded(t *testing.T) {
	client := &stubClient{responses: []AssistantMessage{
		{Content: "初稿"}, {Content: "invalid"},
		{Content: "修订稿"}, {Content: "invalid"},
	}}
	app := NewWithOptions(client, "test", Options{Stage: StageConfig{RepeatedFailureLimit: 2}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "请逐项审核方案并说明依据"}}, 10)
	if err != nil || result.Outcome.Status != turn.BudgetLimited || result.Outcome.Reason != "delivery_review_limit" || len(client.messages) != 4 {
		t.Fatalf("outcome=%+v requests=%d err=%v", result.Outcome, len(client.messages), err)
	}
}
