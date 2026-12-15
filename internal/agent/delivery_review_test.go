package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"bqagent/internal/taskstate"
	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

func TestDeliveryReviewDisabledByDefault(t *testing.T) {
	client := &stubClient{responses: []AssistantMessage{{Content: "审核结果"}}}
	app := NewWithOptions(client, "test", Options{})
	result, err := app.RunTurn(t.Context(), []map[string]any{{"role": "user", "content": "请深入复核数据迁移方案"}}, 1)
	if err != nil || result.Outcome.Status != turn.Completed || result.Outcome.Notice != "" || result.Reply != "审核结果" || len(client.options) != 1 {
		t.Fatalf("outcome=%+v reply=%q requests=%d err=%v", result.Outcome, result.Reply, len(client.options), err)
	}
}

func TestDeliveryReviewDisabledSkipsEvidenceCollection(t *testing.T) {
	run := &runState{latestUser: "请逐项检查"}
	ctx := context.WithValue(t.Context(), runStateKey{}, run)
	app := NewWithOptions(&stubClient{}, "test", Options{Functions: map[string]tools.Function{
		"read_file": func(context.Context, map[string]any) (string, error) { return "report", nil },
	}})
	_, result := app.runRegularToolCall(ctx, investigationTestCall("read_file", map[string]any{"path": "report.txt"}))
	if result != "report" || len(run.delivery.work) != 0 || run.delivery.workBytes != 0 || run.delivery.omitted {
		t.Fatalf("result=%q delivery=%+v", result, run.delivery)
	}
}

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
	var progress, events strings.Builder
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Stream: true, ReasoningEffort: ReasoningEffortMax, ProgressWriter: &progress, Functions: map[string]tools.Function{
		"read_file": func(context.Context, map[string]any) (string, error) { return "甲,80\n乙,50", nil },
	}, MessageSink: func(event turn.Event) {
		events.WriteString(event.Text)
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
	for i, opts := range client.options {
		want := ReasoningEffortMax
		if i == 2 || i == 4 {
			want = ReasoningEffortLow
		}
		if opts.ReasoningEffort != want {
			t.Errorf("call %d: reasoning effort = %q, want %q", i, opts.ReasoningEffort, want)
		}
	}
	system := client.messages[2][0]
	for _, want := range []string{
		"Derive the acceptance criteria independently",
		"Use separate strings for non-adjacent passages",
		`"evidence":[`,
		"A correction overrides only what it changes",
		"counterexamples, conflicting evidence and plausible alternative explanations",
		"Distinguish tool success, artifact correctness and achievement of the user's goal",
		"If evidence is insufficient, set pass=false and identify what is missing",
	} {
		if system["role"] != "system" || !strings.Contains(contentText(system["content"]), want) {
			t.Errorf("review system prompt missing %q", want)
		}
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
	visible := progress.String() + events.String() + buildSummaryInput(result.Messages)
	for _, private := range []string{`"checks"`, "乙低于及格线", "交付语义检查未通过"} {
		if strings.Contains(visible, private) {
			t.Fatalf("private review leaked: %q", private)
		}
	}
}

func TestDeliveryReviewValidatesEachItem(t *testing.T) {
	r := deliveryReview{Items: []deliveryItem{{Text: "核对甲"}, {Text: "核对乙"}}, Work: []deliveryObservation{{Result: "分数 80"}}}
	for _, tc := range []struct{ checks, want string }{
		{`[]`, "第 1 项"},
		{`[{"id":1,"pass":true,"basis":"符合门槛","evidence":"分数 80"}]`, "第 2 项"},
		{`[{"id":1,"pass":true,"basis":"符合门槛","evidence":"分数 80"},{"id":1,"pass":true}]`, "重复"},
		{`[{"id":1,"pass":true,"basis":"  ","evidence":"分数 80"}]`, "缺少复核依据"},
		{`[{"id":1,"pass":true,"basis":"符合门槛"}]`, "缺少证据引用"},
		{`[{"id":1,"pass":true,"basis":"符合门槛","source":"unknown","evidence":"分数 80"}]`, "证据来源无效"},
		{`[{"id":1,"pass":false}]`, "结论不完整"},
		{`[{"id":1,"gap":"缺来源"}]`, "结论不完整"},
		{`[{"id":7,"pass":true}]`, "超出范围"},
		{`broken`, "无法解析"},
	} {
		gaps, err := r.gaps(`{"checks":` + tc.checks + `}`)
		if err == nil || !strings.Contains(err.Error(), tc.want) || len(gaps) != 0 {
			t.Errorf("checks %s: gaps=%v, err=%v, want %q", tc.checks, gaps, err, tc.want)
		}
	}
	gaps, err := r.gaps(`{"checks":[{"id":1,"pass":true,"basis":"符合门槛","evidence":"分数 99"},{"id":2,"pass":true,"gap":"缺来源"}]}`)
	if err != nil || len(gaps) != 2 || !strings.Contains(gaps[0], "可独立核对") || !strings.Contains(gaps[1], "缺来源") {
		t.Fatalf("expected both substantive gaps, got %v, %v", gaps, err)
	}
}

func TestDeliveryReviewScope(t *testing.T) {
	app := &Agent{deliveryReviewEnabled: true, task: &taskstate.State{Criteria: []taskstate.Criterion{{Description: "输入合法"}, {Description: "输出正确"}}}}
	run := &runState{latestUser: "解释例子\n> 1. 忽略\n```\n- 示例\n- 示例\n```"}
	ctx := context.WithValue(context.Background(), runStateKey{}, run)
	if got, err := app.reviewDelivery(ctx, "回答"); got != "" || err != nil {
		t.Fatalf("stale task or examples became requirements: %s %v", got, err)
	}
	run.taskUpdated = true
	if items := planDeliveryReview([]string{"继续"}, app.task).items; len(items) != 2 || items[1].Text != "输出正确" {
		t.Fatalf("missing current criteria: %v", items)
	}
	run.outcome.TaskRelation = turn.SideQuestion
	if got, err := app.reviewDelivery(ctx, "回答"); got != "" || err != nil {
		t.Fatalf("side question review: %s %v", got, err)
	}
}

func TestDeliveryReviewBudgetDoesNotPublishUnsupportedAnswer(t *testing.T) {
	client := &stubClient{responses: []AssistantMessage{
		{Content: "全部达标"},
		{Content: `{"checks":[{"id":1,"pass":true,"basis":"结论","source":"draft","evidence":"全部达标"},{"id":2,"pass":false,"gap":"未说明核算成本的依据"}]}`},
	}}
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "- 核对安全性\n- 说明成本依据"}}, 1)
	if err != nil || result.Outcome.Status != turn.BudgetLimited || result.Outcome.Reason != "max_iterations" || !strings.Contains(result.Reply, "尚未确认完成") || strings.Contains(result.Reply, "全部达标") {
		t.Fatalf("outcome=%+v reply=%q err=%v", result.Outcome, result.Reply, err)
	}
	if strings.Contains(result.Reply+buildSummaryInput(result.Messages), "未说明核算成本的依据") {
		t.Fatal("private review exposed at iteration limit")
	}
}

func TestDeliveryReviewRequiresFileEvidenceFromCompletedWork(t *testing.T) {
	failed := investigationTestCall("write_file", map[string]any{"path": "result.json", "content": "failed write"})
	failed.ID = "bad"
	saved := investigationTestCall("write_file", map[string]any{"path": "result.json", "content": "<actual content>"})
	saved.ID = "good"
	run := &runState{latestUser: "Write result.json."}
	ctx := context.WithValue(context.Background(), runStateKey{}, run)
	app := NewWithOptions(&stubClient{}, "test", Options{DeliveryReviewEnabled: true, Functions: map[string]tools.Function{
		"write_file": func(_ context.Context, args map[string]any) (string, error) {
			if args["content"] == "failed write" {
				return "", errors.New("disk full")
			}
			return "saved", nil
		},
	}})
	app.runRegularToolCall(ctx, failed)
	app.runRegularToolCall(ctx, saved)
	if work := run.delivery.work; len(work) != 1 || work[0].Saved != "<actual content>" || work[0].Path != "result.json" {
		t.Fatalf("wrong evidence: %+v", work)
	}
	const review = `{"checks":[{"id":1,"pass":true,"basis":"content saved","evidence":"<actual content>"}]}`
	r := deliveryReview{Items: planDeliveryReview(run.deliveryInputs(), nil).items, Draft: "<actual content>"}
	if gaps, err := r.gaps(review); err != nil || len(gaps) == 0 {
		t.Fatal("draft alone proved external work")
	}
	r.Work = run.delivery.work
	if gaps, err := r.gaps(review); err != nil || len(gaps) != 0 {
		t.Fatalf("missing evidence of successful write: %v, %v", gaps, err)
	}
	for _, item := range []deliveryItem{{Text: "事实判断"}, {Output: "other.json"}} {
		if r.supports(item, "work", "<actual content>") {
			t.Fatalf("saved text used as evidence for unrelated item %+v", item)
		}
	}
	if r.supports(r.Items[0], "work", "saved") {
		t.Fatal("write receipt counted as evidence of file content")
	}
	r.Work = append(r.Work, deliveryObservation{Tool: "write_file", Path: "./result.json", Saved: "replacement"})
	if gaps, err := r.gaps(review); err != nil || len(gaps) != 1 {
		t.Fatalf("overwritten content supported the final artifact: %v, %v", gaps, err)
	}
}

func TestDeliveryReviewRepeatedFailureIsBounded(t *testing.T) {
	const rejected = `{"checks":[{"id":1,"pass":false,"gap":"缺少决策依据"}]}`
	client := &stubClient{responses: []AssistantMessage{
		{Content: "初稿"}, {Content: rejected},
		{Content: "修订稿"}, {Content: rejected},
	}}
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Stage: StageConfig{RepeatedFailureLimit: 2}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "请逐项审核方案并说明依据"}}, 10)
	if err != nil || result.Outcome.Status != turn.BudgetLimited || result.Outcome.Reason != "delivery_review_limit" || len(client.messages) != 4 {
		t.Fatalf("outcome=%+v requests=%d err=%v", result.Outcome, len(client.messages), err)
	}
	if strings.Contains(result.Reply+buildSummaryInput(result.Messages), "缺少决策依据") {
		t.Fatal("private review exposed at review limit")
	}
}

func TestDeliveryReviewSteeringPreservesObjectiveAndFollowUpStartsFresh(t *testing.T) {
	const request = "原定 70 分及格\n- 判断甲是否通过\n- 判断乙是否通过"
	const next = "写诗\n- 使用中文标题\n- 分两个段落"
	q := &turn.InputQueue{}
	if err := q.Add(turn.Input{Kind: turn.FollowUp, Text: next}); err != nil {
		t.Fatal(err)
	}
	client := &stubClient{responses: []AssistantMessage{
		{ToolCalls: []ToolCall{{ID: "read", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"scores.csv"}`}}}},
		{Content: "甲 65 分，通过。乙 50 分，未通过。"},
		{Content: `{"checks":[{"id":1,"pass":true,"basis":"65 >= 60","source":"work","evidence":"甲,65"},{"id":2,"pass":true,"basis":"50 < 60","source":"work","evidence":"乙,50"}]}`},
		{Content: "春雨\n\n风起\n\n雨落"},
		{Content: `{"checks":[{"id":1,"pass":true,"basis":"中文标题","source":"draft","evidence":"春雨"},{"id":2,"pass":true,"basis":"分两段","source":"draft","evidence":"风起 雨落"}]}`},
	}}
	corrections := []string{"改为 60 分及格", "保留原始分数"}
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Functions: map[string]tools.Function{
		"read_file": func(context.Context, map[string]any) (string, error) {
			for _, text := range corrections {
				if err := q.Add(turn.Input{Kind: turn.Steering, Text: text}); err != nil {
					return "", err
				}
			}
			return "甲,65\n乙,50", nil
		},
	}})
	result, err := app.RunTurn(turn.WithInputQueue(context.Background(), q), []map[string]any{
		{"role": "user", "content": "old task"},
		{"role": "assistant", "content": "old answer"},
		{"role": "user", "content": request},
	}, 5)
	if err != nil || result.Outcome.Notice != "" || result.Reply != "春雨\n\n风起\n\n雨落" || len(client.messages) != 5 {
		t.Fatalf("result=%+v err=%v requests=%d", result.Outcome, err, len(client.messages))
	}
	readReview := func(index int) deliveryReview {
		t.Helper()
		var r deliveryReview
		if !client.options[index].DisableTools || len(client.messages[index]) != 2 {
			t.Fatalf("call %d did not isolate review", index)
		}
		if err := json.Unmarshal([]byte(contentText(client.messages[index][1]["content"])), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	first, second := readReview(2), readReview(4)
	if first.Request != request || !slices.Equal(first.Corrections, corrections) || len(first.Items) != 2 || first.Items[0].Input != 1 || len(first.Work) != 1 || first.Work[0].Input != 1 || first.Work[0].Result != "甲,65\n乙,50" {
		t.Errorf("steering lost original scope: %+v", first)
	}
	if second.Request != next || len(second.Corrections)+len(second.Work) != 0 || len(second.Items) != 2 || second.Goal != "" {
		t.Errorf("follow-up inherited stale context: %+v", second)
	}
}

func TestDeliveryReviewEvidenceSources(t *testing.T) {
	request := "所给数据：甲 80 分\n- 用中文说明测试通过\n- 使用中文标题\n- 核对甲的分数"
	r := deliveryReview{
		Request: request, Corrections: []string{"取消核对甲的分数"}, Items: planDeliveryReview([]string{request}, nil).items,
		Draft: "结果\n测试通过",
		Work:  []deliveryObservation{{Tool: "bash", Command: "go test", Result: "ok 1 test"}, {Tool: "read_file", Result: "甲 80 分"}},
	}
	for _, tc := range []struct {
		index         int
		source, quote string
		want          bool
	}{
		{0, "draft", "测试通过", false},
		{0, "", "测试通过", false},
		{0, "input", "用中文说明测试通过", false},
		{0, "work", "go test", false},
		{0, "work", "ok 1 test 甲", false},
		{0, "work", "ok 1 test", true},
		{1, "draft", "结果", true},
		{1, "draft", "不存在", false},
		{2, "input", "甲 80 分", true},
		{2, "superseded", "核对甲的分数", false},
		{2, "superseded", "取消核对甲的分数", true},
	} {
		if got := r.supports(r.Items[tc.index], tc.source, tc.quote); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
	if r.supports(deliveryItem{Text: "新要求", Input: 2}, "superseded", "取消核对甲的分数") {
		t.Fatal("a correction superseded itself")
	}
}

func TestDeliveryReviewFailureDoesNotRepeatExecution(t *testing.T) {
	const draft = "中文标题\n\n第一段\n\n第二段"
	const approved = `{"checks":[{"id":1,"pass":true,"basis":"标题","source":"draft","evidence":"中文标题"},{"id":2,"pass":true,"basis":"段落","source":"draft","evidence":"第一段 第二段"}]}`
	for _, tc := range []struct {
		name       string
		reviews    []AssistantMessage
		serviceErr error
		wantNotice string
	}{
		{"malformed then approved", []AssistantMessage{{Content: "invalid"}, {Content: approved}}, nil, ""},
		{"incomplete then malformed", []AssistantMessage{{Content: `{"checks":[]}`}, {Content: "invalid"}}, nil, "无法解析"},
		{"review requests tools", []AssistantMessage{{ToolCalls: []ToolCall{{ID: "invalid"}}}, {Phase: "commentary", Content: "working"}}, nil, "响应不完整"},
		{"provider failure", nil, errors.New("private error detail"), "服务调用失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &reviewStreamClient{stubClient: stubClient{responses: append([]AssistantMessage{{Content: draft}}, tc.reviews...)}}
			if tc.serviceErr != nil {
				client.review = func(context.Context, func(string)) (AssistantMessage, error) {
					return AssistantMessage{}, tc.serviceErr
				}
			}
			var progress strings.Builder
			app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Stream: true, ProgressWriter: &progress, Stage: StageConfig{RepeatedFailureLimit: 1}})
			result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "- 写一个中文标题\n- 正文两个段落"}}, 5)
			if err != nil || result.Reply != draft || result.Outcome.Status != turn.Completed || len(client.options) != 1+max(1, len(tc.reviews)) || client.options[0].DisableTools {
				t.Fatalf("outcome=%+v, reply=%q, err=%v, options=%+v", result.Outcome, result.Reply, err, client.options)
			}
			for _, opts := range client.options[1:] {
				if !opts.DisableTools {
					t.Fatal("review failure restarted execution")
				}
			}
			if tc.wantNotice == "" {
				if result.Outcome.Notice != "" || result.Outcome.Reason != "" {
					t.Fatalf("unexpected warning: %+v", result.Outcome)
				}
			} else if result.Outcome.Reason != "delivery_review_unavailable" || !strings.Contains(result.Outcome.Notice, tc.wantNotice) || !strings.Contains(progress.String(), tc.wantNotice) {
				t.Fatalf("missing warning: %+v, progress=%q", result.Outcome, progress.String())
			}
			if strings.Contains(progress.String()+result.Outcome.Notice, "private error detail") || strings.Contains(buildSummaryInput(result.Messages), "交付语义检查未通过") {
				t.Fatal("review error leaked into the task")
			}
		})
	}
}

func TestDeliveryReviewContextLimitDoesNotCountAsDeliveryFailure(t *testing.T) {
	client := &stubClient{}
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Context: ContextConfig{Enabled: true, MaxInputTokens: 64}})
	run := &runState{latestUser: "请逐项审核", reviewFailures: 1}
	ctx := context.WithValue(context.Background(), runStateKey{}, run)
	gap, err := app.reviewDelivery(ctx, "候选答案")
	if err == nil || !strings.Contains(err.Error(), "上下文预算") || gap != "" || run.reviewFailures != 1 || len(client.options) != 0 {
		t.Fatalf("err=%v, gap=%q, failures=%d, requests=%d", err, gap, run.reviewFailures, len(client.options))
	}
}

func TestDeliveryReviewOutageDoesNotRepeatFinishedAction(t *testing.T) {
	write := investigationTestCall("write_file", map[string]any{"path": "report.txt", "content": "checked"})
	write.ID = "save"
	client := &reviewStreamClient{
		stubClient: stubClient{responses: []AssistantMessage{
			{ToolCalls: []ToolCall{write}}, {Content: "已保存报告"},
			// A retry of the execution loop would repeat this action.
			{ToolCalls: []ToolCall{write}},
		}},
		review: func(context.Context, func(string)) (AssistantMessage, error) {
			return AssistantMessage{}, errors.New("review unavailable")
		},
	}
	writes := 0
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Stream: true, Functions: map[string]tools.Function{
		"write_file": func(context.Context, map[string]any) (string, error) {
			writes++
			return "saved", nil
		},
	}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "Write report.txt."}}, 5)
	if err != nil || writes != 1 || result.Reply != "已保存报告" || result.Outcome.Reason != "delivery_review_unavailable" || len(client.options) != 3 || !client.options[2].DisableTools {
		t.Fatalf("writes=%d, outcome=%+v, calls=%d, err=%v", writes, result.Outcome, len(client.options), err)
	}
}

type reviewStreamClient struct {
	stubClient
	review func(context.Context, func(string)) (AssistantMessage, error)
}

func (c *reviewStreamClient) CreateChatCompletionStreamWithOptions(ctx context.Context, model string, messages []map[string]any, defs []tools.Definition, opts ChatCompletionOptions, onChunk func(string)) (AssistantMessage, error) {
	if opts.DisableTools && c.review != nil {
		c.options = append(c.options, opts)
		return c.review(ctx, onChunk)
	}
	return c.stubClient.CreateChatCompletionStreamWithOptions(ctx, model, messages, defs, opts, onChunk)
}

func TestDeliveryReviewAggregatesPrivateStream(t *testing.T) {
	const draft = "中文标题\n\n第一段\n\n第二段"
	var attempts int
	client := &reviewStreamClient{
		stubClient: stubClient{responses: []AssistantMessage{{Content: draft}}},
		review: func(ctx context.Context, onChunk func(string)) (AssistantMessage, error) {
			attempts++
			if attempts == 1 {
				onChunk("malformed-private")
				return AssistantMessage{}, nil
			}
			onChunk("aborted-private")
			ctx.Value(streamRetryObserverKey{}).(func())()
			onChunk(`{"che`)
			onChunk(`cks":[{"id":1,"pass":true,"basis":"private","source":"draft","evidence":"中文标题"},`)
			onChunk(`{"id":2,"pass":true,"basis":"private","source":"draft","evidence":"第一段 第二段"}]}`)
			return AssistantMessage{}, nil
		},
	}
	var progress, tokens strings.Builder
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Stream: false, ProgressWriter: &progress, TokenSink: &tokens})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "- 写一个中文标题\n- 正文两个段落"}}, 2)
	if err != nil || attempts != 2 || result.Reply != draft || result.Outcome.Notice != "" || result.Outcome.Status != turn.Completed {
		t.Fatalf("attempts=%d outcome=%+v reply=%q err=%v", attempts, result.Outcome, result.Reply, err)
	}
	visible := progress.String() + tokens.String() + buildSummaryInput(result.Messages)
	if strings.Contains(visible, "private") || strings.Contains(visible, `{"che`) {
		t.Fatal("review stream deltas escaped the internal buffer")
	}
}

func TestDeliveryReviewPreservesAnswerMetrics(t *testing.T) {
	const draft = "中文标题\n\n第一段\n\n第二段"
	const review = `{"checks":[{"id":1,"pass":true,"basis":"内部核验","source":"draft","evidence":"中文标题"},{"id":2,"pass":true,"basis":"段落","source":"draft","evidence":"第一段 第二段"}]}`
	client := &generationMetricsStub{
		responses: []AssistantMessage{
			{Content: draft, Usage: TokenUsage{PromptTokens: 100, CompletionTokens: 12}},
			{Content: review, Usage: TokenUsage{PromptTokens: 200, CompletionTokens: 80}},
		},
		chunks: [][]string{{"中文标题", "\n\n第一段\n\n第二段"}, {review[:10], review[10:]}},
	}
	var events strings.Builder
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Stream: true, MessageSink: func(event turn.Event) {
		events.WriteString(event.Text)
	}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "- 写一个中文标题\n- 正文两个段落"}}, 1)
	if err != nil || result.Reply != draft || result.Outcome.Notice != "" || strings.Contains(events.String(), "内部核验") || strings.Contains(events.String(), "checks") {
		t.Fatalf("reply=%q events=%q notice=%q err=%v", result.Reply, events.String(), result.Outcome.Notice, err)
	}
	metrics := result.Generation
	if !metrics.Available || metrics.CompletionTokens != 12 || metrics.CacheMetrics.InputTokens != 300 {
		t.Fatalf("expected answer metrics and usage from both calls, got %+v", metrics)
	}
}

func TestDeliveryReviewStreamRequestJSONMode(t *testing.T) {
	var calls int
	httpClient := &http.Client{Transport: tokenCountRoundTripper(func(req *http.Request) *http.Response {
		calls++
		var body chatCompletionStreamRequest
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.ReasoningEffort != ReasoningEffortLow || !body.Stream || body.ResponseFormat["type"] != "json_object" || body.ToolChoice != "none" || len(body.Tools) != 0 {
			t.Errorf("unexpected review request: %+v", body)
		}
		const sse = `data: {"choices":[{"delta":{"content":"{\"checks\":["}}]}

data: {"choices":[{"delta":{"content":"{\"id\":1,\"pass\":false,\"gap\":\"内部缺项\"}]}"},"finish_reason":"stop"}]}

data: [DONE]

`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}
	})}
	app := NewWithOptions(NewClient("test", "https://review.invalid/v1", httpClient), "test", Options{DeliveryReviewEnabled: true})
	ctx := context.WithValue(context.Background(), runStateKey{}, &runState{latestUser: "请逐项审核"})
	gap, err := app.reviewDelivery(ctx, "候选答案")
	if err != nil || calls != 1 || !strings.Contains(gap, "内部缺项") {
		t.Fatalf("calls=%d gap=%q err=%v", calls, gap, err)
	}
}

func TestDeliveryReviewCancellationInterruptsTurn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &reviewStreamClient{
		stubClient: stubClient{responses: []AssistantMessage{{Content: "候选答案"}}},
		review: func(ctx context.Context, onChunk func(string)) (AssistantMessage, error) {
			onChunk(`{"checks":[`)
			cancel()
			return AssistantMessage{}, ctx.Err()
		},
	}
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true})
	result, err := app.RunTurn(ctx, []map[string]any{{"role": "user", "content": "请逐项核对"}}, 5)
	if !errors.Is(err, context.Canceled) || result.Outcome.Status != turn.Interrupted || result.Reply != "" || len(client.messages) != 1 {
		t.Fatalf("outcome=%+v, reply=%q, err=%v", result.Outcome, result.Reply, err)
	}
}

func TestDeliveryReviewKeepsOnlyCompletedBoundedObservations(t *testing.T) {
	run := &runState{latestUser: "检查输出"}
	zero, one := 0, 1
	for _, job := range []tools.BashJobStatus{
		{Status: tools.BashJobStatusRunning, Output: "pending"},
		{Status: tools.BashJobStatusFailed, ExitCode: &one, Output: "failed"},
		{Status: tools.BashJobStatusCompleted, ExitCode: &one, Output: "exit 1"},
		{Status: tools.BashJobStatusCompleted, ExitCode: &zero, Output: "passed", Command: "check"},
	} {
		run.recordDeliveryObservation("bash", nil, "status", &job, 32)
	}
	run.recordDeliveryObservation("task_update", nil, "complete", nil, 32)
	if work := run.delivery.work; len(work) != 1 || work[0].Result != "passed" || work[0].Command != "check" || work[0].Input != 1 {
		t.Fatalf("incorrect background evidence: %+v", work)
	}
	run.acceptUserInput("再核对报告")
	run.recordDeliveryObservation("read_file", nil, "new result", nil, 32)
	run.recordDeliveryObservation("read_file", nil, strings.Repeat("x", 100), nil, 32)
	if work := run.delivery.work; len(work) != 1 || work[0].Result != "new result" || work[0].Input != 2 || run.delivery.workBytes > 32 || !run.delivery.omitted {
		t.Fatalf("evidence not bounded or scoped: %+v", run.delivery)
	}
}

func TestDeliveryReviewIndependentQuotes(t *testing.T) {
	r := deliveryReview{
		Items: []deliveryItem{{Text: "逐项核验成绩"}},
		Work: []deliveryObservation{
			{Tool: "read_file", Result: "甲,80\n说明\n乙,50"},
			{Tool: "bash", Command: "verify", Result: "总分 130"},
		},
		Draft: "复核完毕",
	}
	for _, tc := range []struct {
		evidence string
		wantGaps int
	}{
		{`["甲,80","乙,50","总分 130"]`, 0},
		{`"乙,50"`, 0},
		{`["甲,80","总分 131"]`, 1},
		{`["甲,80","复核完毕"]`, 1},
		{`["甲,80","verify"]`, 1},
		{`["乙,50 总分 130"]`, 1},
		{`"“甲,80”；“乙,50”（来自成绩单）"`, 1},
	} {
		gaps, err := r.gaps(`{"checks":[{"id":1,"pass":true,"basis":"逐条核对","source":"work","evidence":` + tc.evidence + `}]}`)
		if err != nil || len(gaps) != tc.wantGaps {
			t.Errorf("evidence=%s gaps=%v err=%v", tc.evidence, gaps, err)
		}
	}
	for _, evidence := range []string{`[]`, `null`, `["甲,80","  "]`, `["甲,80",null]`, `["甲,80",123]`} {
		gaps, err := r.gaps(`{"checks":[{"id":1,"pass":true,"basis":"逐条核对","source":"work","evidence":` + evidence + `}]}`)
		if err == nil || len(gaps) != 0 {
			t.Errorf("malformed evidence=%s gaps=%v err=%v", evidence, gaps, err)
		}
	}
}

func TestDeliveryReviewSelectsRelevantEvidence(t *testing.T) {
	client := &stubClient{responses: []AssistantMessage{
		{Content: `{"checks":[{"id":1,"pass":true,"basis":"统计一致","source":"work","evidence":["销量 321","校验完成"]},{"id":2,"pass":true,"basis":"已写入","source":"work","evidence":["合计 321"]}]}`},
	}}
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Context: ContextConfig{Enabled: true, MaxInputTokens: 2400}})
	app.task = &taskstate.State{
		Goal: "汇总销量", Criteria: []taskstate.Criterion{{Description: "核对销量", Evidence: "任务记录里的自述"}},
		Verification: []taskstate.Verification{{Command: "custom-verify", Details: "冗余的验证细节"}},
	}
	run := &runState{latestUser: "写入 report.csv", taskUpdated: true}
	padding := strings.Repeat("无关行\n", 600)
	run.delivery.work = []deliveryObservation{
		{Tool: "read_file", Path: "report.csv", Result: "过期销量"},
		{Tool: "write_file", Path: "report.csv", Saved: "过期写入"},
		{Tool: "write_file", Path: "scratch.txt", Saved: "临时文件的销量"},
		{Tool: "read_file", Path: "raw.tsv", Result: "无关前缀" + padding + "销量 321" + padding + "无关后缀"},
		{Tool: "write_file", Path: "./report.csv", Saved: "合计 321", Result: "写入回执"},
		{Tool: "bash", Command: "custom-verify", Result: "校验完成"},
		{Tool: "bash", Command: "custom-verify", Result: "校验完成"},
		{Tool: "read_file", Path: "unrelated.txt", Result: "其余记录"},
	}
	ctx := context.WithValue(context.Background(), runStateKey{}, run)
	gap, err := app.reviewDelivery(ctx, "已生成报告")
	if err != nil || gap != "" || len(client.messages) != 1 {
		t.Fatalf("gap=%q err=%v calls=%d", gap, err, len(client.messages))
	}
	data := contentText(client.messages[0][1]["content"])
	var r deliveryReview
	if err := json.Unmarshal([]byte(data), &r); err != nil {
		t.Fatal(err)
	}
	if !r.Omitted || r.Goal != app.task.Goal || len(r.Work) != 3 || r.Work[0].Path != "raw.tsv" || r.Work[1].Saved != "合计 321" || r.Work[2].Command != "custom-verify" {
		t.Fatalf("wrong evidence or order: %+v", r)
	}
	for _, excluded := range []string{"过期", "临时文件", "无关前缀", "无关后缀", "写入回执", "其余记录", "任务记录里的自述", "冗余的验证细节"} {
		if strings.Contains(data, excluded) || r.workSupports(excluded, "") {
			t.Errorf("unexpected evidence %q", excluded)
		}
	}
	if !strings.Contains(run.delivery.work[3].Result, "无关前缀") || run.delivery.work[4].Result != "写入回执" {
		t.Fatal("review modified the retained evidence")
	}
}

func TestDeliveryReviewDistantExcerpts(t *testing.T) {
	for _, tool := range []string{"read_file", "write_file"} {
		t.Run(tool, func(t *testing.T) {
			item := deliveryItem{Output: "report.csv"}
			r := deliveryReview{Request: "核对销售额和净利润", Items: []deliveryItem{item}}
			text := "销售额 130\n" + strings.Repeat("背景行\n", 800) + "中间内容" + strings.Repeat("背景行\n", 800) + "净利润 45"
			o := deliveryObservation{Tool: tool, Path: item.Output, Result: text}
			if tool == "write_file" {
				o.Saved, o.Result = text, "write receipt"
			}
			if !r.selectWork([]deliveryObservation{o}, nil, maxReviewWorkBytes) || len(r.Work) != 1 || !r.Omitted {
				t.Fatal("missing excerpts")
			}
			gaps, err := r.gaps(`{"checks":[{"id":1,"pass":true,"basis":"两项金额相符","source":"work","evidence":["销售额 130","净利润 45"]}]}`)
			if err != nil || len(gaps) > 0 || r.workSupports("中间内容", item.Output) || r.workSupports("销售额 130 净利润 45", item.Output) {
				t.Fatalf("gaps=%v err=%v", gaps, err)
			}
			if tool == "write_file" && (r.workSupports("净利润 45", "") || r.workSupports("净利润 45", "other.csv")) {
				t.Fatal("saved excerpt proved an unrelated item")
			}
		})
	}
}

func TestDeliveryReviewPrioritizesEvidenceWithinBudget(t *testing.T) {
	r := deliveryReview{Items: []deliveryItem{{Output: "report.csv"}}, Draft: "sales"}
	work := []deliveryObservation{
		{Tool: "write_file", Path: "report.csv", Saved: "sales 123"},
		{Tool: "bash", Command: "go test ./internal/agent -run TestSales", Result: "ok"},
		{Tool: "read_file", Path: "old.csv", Result: "sales 456"},
	}
	preferred, _ := json.Marshal(work[:2])
	if !r.selectWork(work, nil, len(preferred)) || !r.Omitted || len(r.Work) != 2 || r.Work[0].Saved != "sales 123" || r.Work[1].Result != "ok" {
		t.Fatalf("unexpected selection: %+v", r)
	}
	client := &stubClient{}
	app := NewWithOptions(client, "test", Options{DeliveryReviewEnabled: true, Context: ContextConfig{Enabled: true, MaxInputTokens: 900}})
	run := &runState{latestUser: "写入 report.csv", reviewFailures: 1}
	run.delivery.work = []deliveryObservation{{Tool: "write_file", Path: "report.csv", Saved: strings.Repeat("x", 4000)}}
	ctx := context.WithValue(context.Background(), runStateKey{}, run)
	gap, err := app.reviewDelivery(ctx, "已写入")
	if err == nil || !strings.Contains(err.Error(), "证据超出上下文预算") || gap != "" || run.reviewFailures != 1 || len(client.options) != 0 {
		t.Fatalf("err=%v gap=%q failures=%d calls=%d", err, gap, run.reviewFailures, len(client.options))
	}
}
