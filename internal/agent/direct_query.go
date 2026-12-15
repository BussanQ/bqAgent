package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

// Match only standalone questions. A request about the contents of a directory,
// a different machine or a particular time zone still needs the normal loop.
func (a *Agent) runtimeAnswer(text string) string {
	if len(text) > 256 {
		return ""
	}
	query := strings.ToLower(strings.Join(strings.Fields(text), " "))
	query = strings.TrimRight(query, "？?。！! ")
	query = strings.TrimSpace(strings.TrimPrefix(query, "请问"))
	switch query {
	case "当前目录", "当前路径", "当前目录路径", "当前工作目录", "当前工作路径", "当前所在目录",
		"工作目录", "工作区根目录", "当前工作区", "当前工作区路径", "当前工作区根目录",
		"当前目录是什么", "当前目录是哪里", "当前目录在哪", "当前目录在哪里", "当前在哪个目录", "当前工作目录是什么", "当前工作目录是哪里", "现在在哪个目录",
		"pwd", "cwd", "current directory", "working directory", "current working directory", "workspace root",
		"what is the current directory", "what's the current directory", "what is the current working directory":
		if a.workspaceRoot != "" {
			return a.workspaceRoot
		}
		dir, _ := os.Getwd()
		return dir
	case "当前模型", "当前使用的模型", "当前是什么模型", "当前模型是什么", "你是什么模型", "你用的是什么模型", "你用的什么模型",
		"which model", "current model", "what model are you", "what model are you using":
		return EffectiveModel(a.model)
	case "当前系统", "当前操作系统", "操作系统是什么", "current os", "operating system":
		return runtime.GOOS
	case "当前处理器架构", "当前cpu架构", "cpu architecture":
		return runtime.GOARCH
	case "今天几号", "今天是几号", "今天的日期", "当前日期", "current date", "today's date":
		return time.Now().Format("2006-01-02")
	case "当前时间", "现在几点", "现在几点了", "现在时间", "current time", "what time is it":
		return time.Now().Format("2006-01-02 15:04:05 -07:00")
	}
	return ""
}

func (loop *AgentLoop) answerRuntimeQuery(ctx, explorationCtx context.Context, history []map[string]any, reply string) iterationResult {
	a, state := loop.agent, turnRun(ctx)
	if a.task != nil && !state.explicitScope {
		state.outcome.TaskRelation = turn.SideQuestion
		state.outcome.TaskRelationReason = "Runtime information query"
	}
	// Use normal delivery to preserve queued input, final events and persistence.
	message := AssistantMessage{Content: reply, Phase: "final_answer"}
	result := loop.review.consider(ctx, explorationCtx, loop, history, answerCandidate{
		message: message, row: message.RequestMessage(), id: state.newItem(), pending: true,
	})
	if result.done && result.err == nil {
		a.writeStreamText(result.reply)
	}
	return result
}

// Only pre-read a single literal file explicitly requested by the user.
// Leave searches, ranges, multiple paths and compound instructions to the model.
var joinedPaths = regexp.MustCompile(`\.[A-Za-z0-9]+(?:和|及|与|再|并|或|然后)`)
var directRead = regexp.MustCompile(`(?i)^(?:请?(?:(?:读取|查看|打开)(?:一下)?|读一下|读[ \t]+)(?:文件[ \t]+)?[ \t]*|(?:please )?(?:read|open|show) (?:(?:the )?file )?)(.+)$`)

func directReadPath(text string) string {
	match := directRead.FindStringSubmatch(strings.TrimSpace(text))
	if match == nil {
		return ""
	}
	path := strings.TrimRight(match[1], "。？")
	path = strings.TrimSpace(strings.TrimSuffix(path, "的内容"))
	if strings.ContainsAny(path, "*?[]{}<>|;，；,。！$") || strings.Contains(path, "://") {
		return ""
	}
	if len(path) > 2 && strings.ContainsAny(path[:1], "`\"'") && path[0] == path[len(path)-1] {
		if !strings.Contains(path[1:len(path)-1], path[:1]) {
			return path[1 : len(path)-1]
		}
		return ""
	}
	if strings.ContainsAny(path, " \t`\"'、") || joinedPaths.MatchString(path) {
		return ""
	}
	base := filepath.Base(path)
	if fileExtension.MatchString(filepath.Ext(base)) || base == "Makefile" || base == "Dockerfile" || base == "README" || base == "LICENSE" {
		return path
	}
	return ""
}

func (a *Agent) hasTool(name string) bool {
	return a.functions[name] != nil && slices.ContainsFunc(a.toolDefinitions, func(d tools.Definition) bool {
		return d.Function.Name == name
	})
}

func (executor ToolExecutor) readKnownFile(ctx, explorationCtx context.Context, history []map[string]any, path string) iterationResult {
	if executor.agent.hasTool("glob") {
		executor.missingFilePattern = "**/" + filepath.Base(path)
	}
	return executor.initialTool(ctx, explorationCtx, history, "read_file", "path", path)
}

// Run through the ordinary tool executor so read limits, permissions, images,
// trace events and the assistant/tool pairing in history all apply.
func (executor ToolExecutor) initialTool(ctx, explorationCtx context.Context, history []map[string]any, name, key, value string) iterationResult {
	args, _ := json.Marshal(map[string]string{key: value})
	call := ToolCall{ID: "call_" + turn.NewID(), Type: "function", Function: FunctionCall{Name: name, Arguments: string(args)}}
	message := AssistantMessage{ToolCalls: []ToolCall{call}}
	row := message.RequestMessage()
	if err := executor.agent.recordMessages(row); err != nil {
		return endIteration("", history, err)
	}
	return executor.execute(ctx, explorationCtx, 1, append(history, row), message.ToolCalls, false)
}
