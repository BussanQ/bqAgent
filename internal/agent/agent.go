package agent

import (
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bqagent/internal/taskstate"
	"bqagent/internal/tools"
	apptrace "bqagent/internal/trace"
	"bqagent/internal/transcript"
	"bqagent/internal/turn"
)

const (
	// DefaultMaxIterations is the single canonical loop cap shared by every mode.
	// With auto-compaction the loop continues on a budget-bounded context, so this
	// is a runaway safety valve, not a task limit. Override with AGENT_MAX_ITERATIONS.
	DefaultMaxIterations                = 1000
	DefaultContextCompressionPercent    = 85
	DefaultContextCompressionTokens     = DefaultContextMaxInputTokens * DefaultContextCompressionPercent / 100
	DefaultContextTargetInputTokens     = 18000 // 9% of the default total budget.
	DefaultContextResponseReserveTokens = 4000
	DefaultContextMaxInputTokens        = 200000
	DefaultContextKeepLastTurns         = 6
	DefaultExactCountTriggerPercent     = 100 // Count exactly when approaching the compression trigger.
	EarlierConversationSummaryPrefix    = "Summary of earlier conversation:\n"
	// maxParallelTools caps how many independent tool calls in one assistant turn
	// run concurrently.
	maxParallelTools                    = 8
	maxTruncatedToolRecoveries          = 3
	maxEmptyFinalRecoveries             = 2
	truncatedToolBatchError             = "Error: Tool batch was not executed because the model output reached its token limit. No side effects occurred. Resend the complete tool-call batch with complete JSON arguments."
	truncatedToolRecoveryStoppedMessage = "Tool-call recovery stopped after repeated output-token truncation. Increase the model output-token limit or request a smaller tool-call batch; no tools from the truncated batches were executed."
	emptyFinalRecoveryPrompt            = "The previous assistant response contained no usable final content. Continue the task from the existing conversation and completed tool results. If additional work or verification is needed, call the required tools now. Otherwise provide a concise final answer stating what was completed and any verification limitations. Do not return an empty response."
	emptySearchRecoveryPrompt           = "The same search returned no results again. Repeating it cannot advance the task. Continue this same turn with different search arguments or another exploration tool such as read_file or bash."
)

var errEmptyFinalResponse = errors.New("model returned an empty final response")

type MessageRecorder interface {
	RecordMessage(message map[string]any) error
}

type ToolEvent struct {
	Edits  *transcript.FileEdits `json:"edits,omitempty"`
	TurnID string                `json:"turn_id,omitempty"`
	Sender string                `json:"sender,omitempty"`
	apptrace.ToolExecution
	Source     string         `json:"source,omitempty"`
	Kind       string         `json:"-"`
	Seq        uint64         `json:"seq"`
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Status     string         `json:"status"`
	Arguments  map[string]any `json:"arguments,omitempty"`
	Preview    string         `json:"preview,omitempty"`
	DurationMS int64          `json:"duration_ms,omitempty"`
	Truncated  bool           `json:"truncated"`
}

type ToolEventSink interface {
	EmitToolEvent(ToolEvent)
}

type ContextCheckpointRecorder interface {
	SaveCheckpointSummary(summary string, tailMessages []map[string]any, systemPrompt string) error
}

type PromptContextCheckpointRecorder interface {
	SaveCheckpointSummaryWithPrompt(summary string, tailMessages []map[string]any, systemPrompt, stableHash string, promptMessageCount int) error
}

type ContextConfig struct {
	Enabled                   bool
	MaxInputTokens            int
	CompressionTriggerTokens  int // Optional absolute override; zero derives from the total budget.
	CompressionTriggerPercent int
	TargetInputTokens         int
	ResponseReserveTokens     int
	KeepLastTurns             int
	ExactCountTriggerPercent  int
	SummarizationEnabled      bool
	SummaryTriggerTokens      int
	SummaryModel              string
}

type promptUsageBaseline struct {
	model            string
	apiType          APIType
	messageHashes    []string
	requestShapeHash string
	promptTokens     int
}

type requestTokenMeasurement struct {
	tokens int
	source string
	exact  bool
}

// StageConfig bounds one interactive exploration stage without changing the
// higher global runaway limit used by CLI runs. When a budget or loop guard is
// reached, the agent produces and persists a checkpoint summary so the next
// user turn can continue from the same session.
type StageConfig struct {
	MaxIterations        int
	Timeout              time.Duration
	LoopProtection       bool
	ImmediateProgress    bool
	EmitProgress         bool
	DuplicateCallLimit   int
	RepeatedFailureLimit int
}

type Options struct {
	ReadOnly bool
	// EnableNativeWebSearch allows adding model-backed search to an explicitly
	// supplied toolset. Default toolsets enable it automatically.
	EnableNativeWebSearch bool

	TurnID          string
	MessageSink     turn.Sink
	TaskRelation    turn.Relation
	TaskStore       taskstate.Store
	SystemPrompt    string
	Prompt          PromptSnapshot
	APIType         APIType
	LogWriter       io.Writer
	ToolDefinitions []tools.Definition
	Functions       map[string]tools.Function
	Recorder        MessageRecorder
	Stream          bool
	WorkspaceRoot   string
	ProgressWriter  io.Writer
	TokenSink       io.Writer
	ToolEventSink   ToolEventSink
	Context         ContextConfig
	Stage           StageConfig
	// DeliveryReviewEnabled opts into on-demand model review. File checks run independently.
	DeliveryReviewEnabled bool
	// InvestigationRoundLimit sets the first convergence budget; subsequent
	// intervals halve toward a decision reminder. Zero defaults; negative disables.
	InvestigationRoundLimit int
	BashJobs                tools.BashJobOptions
	ReasoningEffort         ReasoningEffort
	ServiceTier             string
	Trace                   *apptrace.Recorder
}

type Agent struct {
	readOnly           bool
	webSearchAvailable func() bool

	turnID                  string
	messageSink             turn.Sink
	taskRelation            turn.Relation
	taskStore               taskstate.Store
	task                    *taskstate.State
	client                  ChatCompletionClient
	model                   string
	apiType                 APIType
	logWriter               io.Writer
	systemPrompt            string
	prompt                  PromptSnapshot
	toolDefinitions         []tools.Definition
	functions               map[string]tools.Function
	recorder                MessageRecorder
	checkpointSaver         ContextCheckpointRecorder
	stream                  bool
	workspaceRoot           string
	progressWriter          io.Writer
	tokenSink               io.Writer
	toolEventSink           ToolEventSink
	toolEventSeq            atomic.Uint64
	contextConfig           ContextConfig
	contextUsageMu          sync.Mutex
	promptUsage             promptUsageBaseline
	stageConfig             StageConfig
	investigationRoundLimit int
	deliveryReviewEnabled   bool
	bashJobOptions          tools.BashJobOptions
	reasoningEffort         ReasoningEffort
	serviceTier             string
	trace                   *apptrace.Recorder
}

func New(client ChatCompletionClient, model string, logWriter io.Writer) *Agent {
	return NewWithOptions(client, model, Options{LogWriter: logWriter})
}

func NewWithOptions(client ChatCompletionClient, model string, options Options) *Agent {
	model = EffectiveModel(model)
	searchClient, _ := client.(nativeWebSearcher)

	logWriter := synchronizeLogWriter(options.LogWriter)
	progressWriter := synchronizeLogWriter(options.ProgressWriter)
	tokenSink := synchronizeLogWriter(options.TokenSink)

	prompt := options.Prompt
	if strings.TrimSpace(prompt.Stable) == "" {
		prompt.Stable = options.SystemPrompt
	}
	prompt = NewPromptSnapshot(prompt.Stable, prompt.SessionContext, model, options.APIType)
	systemPrompt := prompt.Combined()
	if client != nil && options.Trace != nil {
		client = &instrumentedClient{inner: client, logWriter: logWriter, progressWriter: progressWriter, trace: options.Trace, stableHash: prompt.StableHash}
	} else {
		client = instrumentChatCompletionClient(client, logWriter, progressWriter)
	}
	client = instrumentGenerationMetrics(client)

	definitions := options.ToolDefinitions
	if definitions == nil {
		definitions = tools.Definitions()
	} else {
		definitions = cloneDefinitions(definitions)
	}

	functions := options.Functions
	if functions == nil {
		functions = tools.RegistryWithOptions(tools.Options{WorkspaceRoot: options.WorkspaceRoot})
	} else {
		functions = cloneFunctionMap(functions)
	}

	contextConfig := options.Context
	contextConfig = normalizeContextConfig(contextConfig)

	var checkpointSaver ContextCheckpointRecorder
	if saver, ok := options.Recorder.(ContextCheckpointRecorder); ok {
		checkpointSaver = saver
	}

	app := &Agent{readOnly: options.ReadOnly,
		turnID: options.TurnID, messageSink: options.MessageSink, taskRelation: options.TaskRelation,
		taskStore:               options.TaskStore,
		client:                  client,
		model:                   model,
		apiType:                 NormalizeAPIType(string(options.APIType)),
		logWriter:               logWriter,
		progressWriter:          progressWriter,
		systemPrompt:            systemPrompt,
		prompt:                  prompt,
		toolDefinitions:         definitions,
		functions:               functions,
		recorder:                options.Recorder,
		checkpointSaver:         checkpointSaver,
		stream:                  options.Stream,
		workspaceRoot:           options.WorkspaceRoot,
		tokenSink:               tokenSink,
		toolEventSink:           options.ToolEventSink,
		contextConfig:           contextConfig,
		stageConfig:             normalizeStageConfig(options.Stage),
		investigationRoundLimit: investigationRoundLimit(options.InvestigationRoundLimit),
		deliveryReviewEnabled:   options.DeliveryReviewEnabled,
		bashJobOptions:          options.BashJobs,
		reasoningEffort:         options.ReasoningEffort,
		serviceTier:             options.ServiceTier,
		trace:                   options.Trace,
	}
	if options.EnableNativeWebSearch || (options.ToolDefinitions == nil && options.Functions == nil) {
		app.installNativeWebSearch(searchClient)
	}
	app.installTaskTool()
	return app
}

func cloneDefinitions(definitions []tools.Definition) []tools.Definition {
	cloned := make([]tools.Definition, len(definitions))
	copy(cloned, definitions)
	return cloned
}

func cloneFunctionMap(functions map[string]tools.Function) map[string]tools.Function {
	cloned := make(map[string]tools.Function, len(functions))
	for name, function := range functions {
		cloned[name] = function
	}
	return cloned
}
