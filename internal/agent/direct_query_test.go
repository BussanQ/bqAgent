package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

func TestStandaloneRuntimeQueriesSkipProviderAndTools(t *testing.T) {
	root := t.TempDir()
	for question, want := range map[string]string{
		"当前目录": root, "请问当前工作目录是什么？": root, "PWD": root, "workspace root": root,
		"当前模型": "actual-model", "which model?": "actual-model", "当前操作系统": runtime.GOOS,
		"当前时间": "", "今天几号": "",
	} {
		t.Run(question, func(t *testing.T) {
			client, events := &stubClient{}, &recordingToolEventSink{}
			var finals []string
			active := activeTestTask()
			store := &memoryTaskStore{state: &active}
			app := NewWithOptions(client, "actual-model", Options{
				WorkspaceRoot: root, ToolEventSink: events, Stream: true, TaskStore: store,
				MessageSink: func(e turn.Event) {
					if e.Kind == "message.completed" && e.Phase == "final_answer" {
						finals = append(finals, e.Text)
					}
				},
			})
			result, err := app.RunTurn(context.Background(), []map[string]any{
				{"role": "assistant", "content": "stale answer"},
				{"role": "user", "content": question},
			}, 1)
			if err != nil || len(client.messages) != 0 || len(events.events) != 0 || result.Generation.Available {
				t.Fatalf("err=%v model=%d events=%v generation=%+v", err, len(client.messages), events.events, result.Generation)
			}
			switch question {
			case "今天几号":
				_, err = time.Parse("2006-01-02", result.Reply)
			case "当前时间":
				_, err = time.Parse("2006-01-02 15:04:05 -07:00", result.Reply)
			default:
				if result.Reply != want {
					t.Fatalf("reply = %q, want %q", result.Reply, want)
				}
			}
			last := result.Messages[len(result.Messages)-1]
			if err != nil || last["content"] != result.Reply || last["role"] != "assistant" || len(finals) != 1 || finals[0] != result.Reply || result.Outcome.TaskRelation != turn.SideQuestion || result.Outcome.Status != turn.Completed || store.state.Status != "active" {
				t.Fatalf("result=%+v finals=%v err=%v", result, finals, err)
			}
		})
	}
}

func TestDirectQueryLeavesCompoundAndMultimodalInputToProvider(t *testing.T) {
	for _, content := range []any{
		"当前目录有哪些文件？", "当前目录，读取 go.mod", "pwd && ls",
		"读取 a.go 和 b.go", "读取a.go、b.go", "读取a.go然后修改b.go", "读取a.go和b.go",
		"read *.md", "read https://example.org/doc.md", "查看 README.md 前三行", "不要读取 go.mod",
		[]any{map[string]any{"type": "text", "text": "当前目录"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,YQ=="}}},
	} {
		client, events := &stubClient{responses: []AssistantMessage{{Content: "model"}}}, &recordingToolEventSink{}
		app := NewWithOptions(client, "test", Options{WorkspaceRoot: t.TempDir(), ToolEventSink: events})
		result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": content}}, 1)
		if err != nil || result.Reply != "model" || len(client.messages) != 1 || len(events.events) != 0 {
			t.Errorf("content=%v reply=%s err=%v calls=%d events=%v", content, result.Reply, err, len(client.messages), events.events)
		}
	}
}

func TestDirectReadRecognizesLiteralPaths(t *testing.T) {
	for request, want := range map[string]string{
		"读取文件 go.mod 的内容。":               "go.mod",
		"查看一下 docs/说明.md":                "docs/说明.md",
		"读一下 Dockerfile":                 "Dockerfile",
		"read file src/main.go":          "src/main.go",
		"open 'config with spaces.json'": "config with spaces.json",
		"读取 `src/config`":                "src/config",
	} {
		if got := directReadPath(request); got != want {
			t.Errorf("%q resolved to %q, want %q", request, got, want)
		}
	}
}

func TestDirectReadBeforeMissingPathSearch(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "docs"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "report one.md"), []byte("Contents from workspace"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		request string
		want    []string
		last    string
	}{
		{"请读取 `docs/report one.md`", []string{"read_file"}, "Contents from workspace"},
		{"read \"reports/report one.md\"", []string{"read_file", "glob"}, "docs/report one.md"},
		{"查看 ../denied.md", []string{"read_file"}, "Error:"},
	} {
		t.Run(tc.request, func(t *testing.T) {
			client, events := &stubClient{responses: []AssistantMessage{{Content: "done"}}}, &recordingToolEventSink{}
			app := NewWithOptions(client, "test", Options{WorkspaceRoot: root, ToolEventSink: events})
			result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": tc.request}}, 1)
			if err != nil || len(client.messages) != 1 || result.Reply != "done" {
				t.Fatalf("result=%+v calls=%d err=%v", result, len(client.messages), err)
			}
			var names []string
			for _, e := range events.events {
				if e.Kind == "tool_start" {
					names = append(names, e.Name)
				}
			}
			rows := extractToolMessages(client.messages[0])
			if !equalStrings(names, tc.want) || len(rows) != len(tc.want) || !strings.Contains(contentText(rows[len(rows)-1]["content"]), tc.last) {
				t.Fatalf("tools=%v rows=%v", names, rows)
			}
			for i, row := range rows {
				if row["tool_call_id"] == "" || row["tool_call_id"] != events.events[2*i].ID {
					t.Fatalf("lost tool pairing: %+v", row)
				}
			}
		})
	}
}

func TestDirectReadRespectsUnavailableToolsAndDeniedPaths(t *testing.T) {
	for _, restricted := range []bool{true, false} {
		client := &stubClient{responses: []AssistantMessage{{Content: "done"}}}
		options := Options{Functions: map[string]tools.Function{
			"read_file": func(context.Context, map[string]any) (string, error) { return "", fs.ErrPermission },
			"glob": func(context.Context, map[string]any) (string, error) {
				t.Fatal("searched after denied read")
				return "", errors.New("unexpected search")
			},
		}}
		if restricted {
			options.ToolDefinitions = []tools.Definition{}
		}
		app := NewWithOptions(client, "test", options)
		_, err := app.Run(context.Background(), "读取 go.mod", 1)
		if err != nil || len(client.messages) != 1 || (len(extractToolMessages(client.messages[0])) == 0) != restricted {
			t.Fatalf("restricted=%t err=%v messages=%v", restricted, err, client.messages)
		}
	}
}

func TestRuntimeQueryStreamsAndRecordsOnce(t *testing.T) {
	var tokens strings.Builder
	recorder := &capturingRecorder{}
	app := NewWithOptions(&stubClient{}, "test", Options{
		Stream: true, TokenSink: &tokens, Recorder: recorder,
	})
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "当前目录"}}, 1)
	if err != nil || result.Reply != dir || tokens.String() != dir || len(recorder.recorded) != 1 || recorder.recorded[0]["content"] != dir {
		t.Fatalf("result=%+v tokens=%q recorded=%v err=%v", result, tokens.String(), recorder.recorded, err)
	}
}

func TestRuntimeQueryHonorsQueuedInput(t *testing.T) {
	for _, kind := range []turn.InputKind{turn.Steering, turn.FollowUp} {
		q := &turn.InputQueue{}
		if err := q.Add(turn.Input{Kind: kind, Text: "请说明目录结构"}); err != nil {
			t.Fatal(err)
		}
		client := &stubClient{responses: []AssistantMessage{{Content: "目录说明"}}}
		app := NewWithOptions(client, "test", Options{WorkspaceRoot: "/example/project"})
		result, err := app.RunTurn(turn.WithInputQueue(context.Background(), q), []map[string]any{{"role": "user", "content": "当前目录"}}, 2)
		if err != nil || result.Reply != "目录说明" || len(client.messages) != 1 {
			t.Fatalf("kind=%s result=%+v err=%v", kind, result, err)
		}
		request := buildSummaryInput(client.messages[0])
		if !strings.Contains(request, "请说明目录结构") || strings.Contains(request, "/example/project") != (kind == turn.FollowUp) {
			t.Fatalf("kind=%s request=%s", kind, request)
		}
	}
}
