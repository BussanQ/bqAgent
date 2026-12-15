package server

import (
	"context"
	"maps"
	"strings"
	"sync/atomic"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/doctor"
	"bqagent/internal/extagent"
	"bqagent/internal/mcp"
	appmemory "bqagent/internal/memory"
	"bqagent/internal/modelcatalog"
	"bqagent/internal/session"
	"bqagent/internal/subagent"
	"bqagent/internal/tools"
	apptrace "bqagent/internal/trace"
	"bqagent/internal/workspace"
)

type ServiceOptions struct {
	MCP                       *mcp.Discovery
	ProviderID                string
	Doctor                    *doctor.Engine
	WorkspaceRoot             string
	AgentDir                  string
	Client                    agent.ChatCompletionClient
	ClientOptions             *agent.ClientOptions
	APIType                   agent.APIType
	Model                     string
	Models                    []string
	ModelDisplayNames         modelcatalog.Names
	SystemPrompt              string
	SystemPromptBuilder       func() (string, error)
	PromptSectionsBuilder     func() (workspace.PromptSections, error)
	ToolDefinitions           []tools.Definition
	Functions                 map[string]tools.Function
	DefaultMaxTurns           int
	ExternalBroker            *extagent.ExternalAgentBroker
	GroupExternalAgentTimeout time.Duration
	Context                   agent.ContextConfig
	BashJobs                  tools.BashJobOptions
	InvestigationRoundLimit   int
	RunTraceEnabled           bool
	TaskToolEnabled           bool
	DeliveryReviewEnabled     bool
	SessionOptions            *session.Options
	Subagents                 *subagent.Manager
	MemoryStore               *appmemory.Store
	GlobalMemoryStore         *appmemory.Store
}

// llmConfiguration is immutable after publication. A turn retains one snapshot
// so provider changes affect only subsequent turns.
type llmConfiguration struct {
	client            agent.ChatCompletionClient
	clientOptions     agent.ClientOptions
	apiType           agent.APIType
	model             string
	models            []configuredModel
	modelDisplayNames modelcatalog.Names
	providerID        string
}

// Service is retained for existing transports.
type Service = ConversationService

// ConversationService owns workspace dependencies shared by all turn entry points.
type ConversationService struct {
	historyIndexes *historyIndexCache
	*llmConfiguration
	llm                       *atomic.Pointer[llmConfiguration]
	mcp                       *mcp.Discovery
	doctor                    *doctor.Engine
	store                     *session.Store
	workspaceRoot             string
	agentDir                  string
	systemPrompt              string
	systemPromptBuilder       func() (string, error)
	promptSectionsBuilder     func() (workspace.PromptSections, error)
	toolDefinitions           []tools.Definition
	functions                 map[string]tools.Function
	maxTurns                  int
	locker                    *KeyedLocker
	externalBroker            *extagent.ExternalAgentBroker
	groupExternalAgentTimeout time.Duration
	context                   agent.ContextConfig
	bashJobOptions            tools.BashJobOptions
	investigationRoundLimit   int
	processGroupStops         *processGroupStopRegistry
	environmentCommands       *environmentCommandGuard
	traceStore                *apptrace.Store
	subagents                 *subagent.Manager
	memoryStore               *appmemory.Store
	globalMemoryStore         *appmemory.Store
	activeTurns               *activeTurnRegistry
	webTurns                  *webTurnRegistry
	taskToolEnabled           bool
	deliveryReviewEnabled     bool
}

func NewService(options ServiceOptions) *Service { return NewConversationService(options) }

func NewConversationService(options ServiceOptions) *ConversationService {
	maxTurns := options.DefaultMaxTurns
	if maxTurns <= 0 {
		maxTurns = agent.DefaultMaxIterations
	}
	sessionOptions := session.DefaultOptions()
	if options.SessionOptions != nil {
		sessionOptions = *options.SessionOptions
	}
	clientOptions := agent.ClientOptions{StreamIdleTimeout: agent.DefaultStreamIdleTimeout, StreamProgressTimeout: agent.DefaultStreamProgressTimeout}
	if options.ClientOptions != nil {
		clientOptions = *options.ClientOptions
	}
	groupExternalAgentTimeout := options.GroupExternalAgentTimeout
	if groupExternalAgentTimeout <= 0 {
		groupExternalAgentTimeout = defaultGroupExternalAgentTimeout
	}
	if strings.TrimSpace(options.AgentDir) != "" {
		sessionOptions.AgentDir = options.AgentDir
	}
	store := session.NewStore(options.WorkspaceRoot, sessionOptions)
	service := &Service{
		historyIndexes: &historyIndexCache{},
		mcp:            options.MCP,
		llmConfiguration: &llmConfiguration{
			providerID:        strings.TrimSpace(options.ProviderID),
			client:            options.Client,
			clientOptions:     clientOptions,
			apiType:           agent.NormalizeAPIType(string(options.APIType)),
			model:             agent.EffectiveModel(options.Model),
			models:            parseConfiguredModels(options.Models),
			modelDisplayNames: maps.Clone(options.ModelDisplayNames),
		},
		llm:                       &atomic.Pointer[llmConfiguration]{},
		store:                     store,
		workspaceRoot:             options.WorkspaceRoot,
		agentDir:                  options.AgentDir,
		systemPrompt:              options.SystemPrompt,
		systemPromptBuilder:       options.SystemPromptBuilder,
		promptSectionsBuilder:     options.PromptSectionsBuilder,
		toolDefinitions:           append(append([]tools.Definition{}, options.ToolDefinitions...), subagentToolDefinitions(options.Subagents != nil)...),
		functions:                 cloneFunctions(options.Functions),
		maxTurns:                  maxTurns,
		locker:                    NewKeyedLocker(),
		externalBroker:            options.ExternalBroker,
		doctor:                    options.Doctor,
		groupExternalAgentTimeout: groupExternalAgentTimeout,
		context:                   options.Context,
		bashJobOptions:            options.BashJobs,
		investigationRoundLimit:   options.InvestigationRoundLimit,
		processGroupStops:         newProcessGroupStopRegistry(),
		environmentCommands:       newEnvironmentCommandGuard(0),
		subagents:                 options.Subagents,
		memoryStore:               options.MemoryStore,
		globalMemoryStore:         options.GlobalMemoryStore,
		activeTurns:               newActiveTurnRegistry(),
		webTurns:                  &webTurnRegistry{},
		taskToolEnabled:           options.TaskToolEnabled,
		deliveryReviewEnabled:     options.DeliveryReviewEnabled,
	}
	service.llm.Store(service.llmConfiguration)
	if options.RunTraceEnabled {
		service.traceStore = apptrace.NewStore(options.WorkspaceRoot)
	}
	return service
}

func (service *Service) ConfigureLLM(providerID string, apiType agent.APIType, apiKey, baseURL, model string, models []string, names modelcatalog.Names) {
	if service == nil {
		return
	}
	apiType = agent.NormalizeAPIType(string(apiType))
	clientOptions := service.withLLMSnapshot().clientOptions
	clientOptions.ProviderID = strings.TrimSpace(providerID)
	service.llm.Store(&llmConfiguration{
		providerID:        clientOptions.ProviderID,
		apiType:           apiType,
		clientOptions:     clientOptions,
		client:            agent.NewClientWithOptions(apiKey, baseURL, apiType, nil, clientOptions),
		model:             agent.EffectiveModel(model),
		models:            parseConfiguredModels(models),
		modelDisplayNames: maps.Clone(names),
	})
}

// The view shares runtime registries and stores, but never reloads LLM fields.
// Nested calls on it therefore use exactly the same provider snapshot.
func (service *Service) withLLMSnapshot() *Service {
	if service == nil || (service.llm == nil && service.llmConfiguration != nil) {
		return service
	}
	view := *service
	if service.llm != nil {
		view.llmConfiguration = service.llm.Load()
	}
	if view.llmConfiguration == nil {
		view.llmConfiguration = &llmConfiguration{}
	}
	view.llm = nil
	return &view
}

func (service *Service) HandleTurn(ctx context.Context, request TurnRequest) (TurnResponse, error) {
	return service.HandleTurnWithOptions(ctx, request, TurnOptions{})
}

func cloneFunctions(functions map[string]tools.Function) map[string]tools.Function {
	cloned := make(map[string]tools.Function, len(functions))
	for name, function := range functions {
		cloned[name] = function
	}
	return cloned
}

// MCPStatus returns the nonblocking discovery snapshot used by interactive UIs.
func (service *Service) MCPStatus() []mcp.ServerStatus {
	return service.mcp.Status()
}
