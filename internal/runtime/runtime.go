package runtime

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/mcp"
	appmemory "bqagent/internal/memory"
	"bqagent/internal/session"
	"bqagent/internal/tools"
)

// mcpDiscoveryTimeout bounds the startup connect+list round trip to all
// configured MCP servers so a slow or unreachable server cannot hang startup.
const mcpDiscoveryTimeout = 15 * time.Second

type Factory struct {
	Config        Config
	WorkspaceRoot string
	AgentDir      string
	MemoryDir     string
	// GlobalMemoryDir is ~/.agent/memory when the workspace has a distinct
	// global agent directory. Empty falls back to AgentDir/memory, then MemoryDir.
	GlobalMemoryDir string
	// Getenv resolves environment variables for MCP config ${VAR} expansion.
	// Nil falls back to os.Getenv inside the MCP loader.
	Getenv func(string) string
	// MCPConfigPath points at .agent/mcp.json. Empty disables MCP discovery.
	MCPConfigPath string
	// MCPConfigPaths are loaded in order; later files override same-named servers.
	MCPConfigPaths []string
	MCPReport      func(mcp.ServerStatus)
	MCPHTTPClient  *http.Client
	// LogWriter receives best-effort MCP discovery warnings. Nil discards them.
	LogWriter io.Writer
}

type Runtime struct {
	MCP                     *mcp.Discovery
	Client                  agent.ChatCompletionClient
	ClientOptions           agent.ClientOptions
	Catalog                 tools.Catalog
	APIType                 agent.APIType
	Model                   string
	Models                  []string
	MaxIterations           int
	InvestigationRoundLimit int
	RunTraceEnabled         bool
	TaskToolEnabled         bool
	DeliveryReviewEnabled   bool
	SessionOptions          session.Options
	WorkspaceRoot           string
	Context                 agent.ContextConfig
	BashJobs                tools.BashJobOptions
	Memory                  *appmemory.Store
	GlobalMemory            *appmemory.Store
}

// Build constructs the runtime and runs MCP discovery synchronously, bounded
// by ctx so an interrupted caller does not wait out the discovery timeout.
func (factory Factory) Build(ctx context.Context) Runtime {
	return factory.build(ctx, false)
}

// BuildBackground leaves remote MCP discovery off the interactive startup path.
// The caller must cancel ctx when the UI/server workspace closes.
func (factory Factory) BuildBackground(ctx context.Context) Runtime {
	return factory.build(ctx, true)
}

func (factory Factory) build(ctx context.Context, background bool) Runtime {
	apiType := agent.NormalizeAPIType(string(factory.Config.APIType))
	model := agent.EffectiveModel(factory.Config.Model)
	clientOptions := agent.ClientOptions{StreamIdleTimeout: factory.Config.StreamIdleTimeout, StreamProgressTimeout: factory.Config.StreamProgressTimeout, ProviderID: factory.Config.ProviderID, NativeWebSearch: factory.Config.NativeWebSearch}
	client := agent.NewClientWithOptions(factory.Config.APIKey, factory.Config.BaseURL, apiType, nil, clientOptions)
	// The effective configuration goes to the run log so a background session
	// can be diagnosed from output.log alone, without RunTrace.
	contextConfig := fmt.Sprintf("context=%t", factory.Config.ContextManagementEnabled)
	if factory.Config.ContextManagementEnabled {
		contextConfig += fmt.Sprintf(" max_input_tokens=%d compression_trigger_percent=%d target_input_tokens=%d summarization=%t", factory.Config.ContextMaxInputTokens, factory.Config.ContextCompressionTriggerPercent, factory.Config.ContextTargetInputTokens, factory.Config.ContextSummarizationEnabled)
	}
	factory.logf("[Runtime] api_type=%s model=%s provider=%s workspace=%s max_iterations=%d investigation_round_limit=%d task_tool=%t run_trace=%t delivery_review=%t %s\n", apiType, model, firstNonEmpty(factory.Config.ProviderID, "env"), factory.WorkspaceRoot, factory.Config.MaxIterations, max(factory.Config.InvestigationRoundLimit, 0), factory.Config.TaskToolEnabled, factory.Config.RunTraceEnabled, factory.Config.DeliveryReviewEnabled, contextConfig)

	var mcpDefinitions []tools.Definition
	var mcpFunctions map[string]tools.Function
	var discovery *mcp.Discovery
	if background {
		discovery = mcp.StartDiscovery(ctx, factory.loadMCPConfig(), factory.Getenv, factory.MCPHTTPClient, factory.logf, factory.MCPReport, mcpDiscoveryTimeout)
	} else {
		mcpDefinitions, mcpFunctions = factory.discoverMCPTools(ctx)
	}
	memoryStore := openMemoryStore(factory.MemoryDir)
	globalMemoryStore := memoryStore
	if globalDir := factory.resolvedGlobalMemoryDir(); globalDir != "" && !sameMemoryPath(globalDir, factory.MemoryDir) {
		globalMemoryStore = openMemoryStore(globalDir)
	}

	catalog := tools.NewCatalog(tools.Options{
		WorkspaceRoot:      factory.WorkspaceRoot,
		AgentDir:           factory.AgentDir,
		BashOutputMaxBytes: factory.Config.BashOutputMaxBytes,
		ReadFileMaxBytes:   factory.Config.ReadFileMaxBytes,
		SearchProvider:     factory.Config.SearchProvider,
		SearchAPIKey:       factory.Config.SearchAPIKey,
		SearchBaseURL:      factory.Config.SearchBaseURL,
		MemoryDir:          factory.MemoryDir,
		MemoryStore:        memoryStore,
		GlobalMemoryStore:  globalMemoryStore,
		ExtraDefinitions:   mcpDefinitions,
		ExtraFunctions:     mcpFunctions,
	})

	return Runtime{
		MCP:                     discovery,
		Client:                  client,
		ClientOptions:           clientOptions,
		Catalog:                 catalog,
		APIType:                 apiType,
		Model:                   model,
		Models:                  append([]string(nil), factory.Config.Models...),
		MaxIterations:           factory.Config.MaxIterations,
		InvestigationRoundLimit: factory.Config.InvestigationRoundLimit,
		RunTraceEnabled:         factory.Config.RunTraceEnabled,
		TaskToolEnabled:         factory.Config.TaskToolEnabled,
		DeliveryReviewEnabled:   factory.Config.DeliveryReviewEnabled,
		SessionOptions: session.Options{
			TranscriptMode: factory.Config.SessionTranscriptMode,
			OutputMaxBytes: factory.Config.SessionOutputMaxBytes,
			AgentDir:       factory.AgentDir,
		},
		WorkspaceRoot: factory.WorkspaceRoot,
		BashJobs:      factory.Config.BashJobs,
		Context: agent.ContextConfig{
			Enabled:                   factory.Config.ContextManagementEnabled,
			MaxInputTokens:            factory.Config.ContextMaxInputTokens,
			CompressionTriggerTokens:  factory.Config.ContextCompressionTriggerTokens,
			CompressionTriggerPercent: factory.Config.ContextCompressionTriggerPercent,
			TargetInputTokens:         factory.Config.ContextTargetInputTokens,
			ResponseReserveTokens:     factory.Config.ContextResponseReserveTokens,
			KeepLastTurns:             factory.Config.ContextKeepLastTurns,
			ExactCountTriggerPercent:  factory.Config.ContextExactCountTriggerPercent,
			SummarizationEnabled:      factory.Config.ContextSummarizationEnabled,
			SummaryTriggerTokens:      factory.Config.ContextSummaryTriggerTokens,
			SummaryModel:              factory.Config.ContextSummaryModel,
		},
		Memory:       memoryStore,
		GlobalMemory: globalMemoryStore,
	}
}

func (factory Factory) resolvedGlobalMemoryDir() string {
	if dir := strings.TrimSpace(factory.GlobalMemoryDir); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(factory.AgentDir); dir != "" {
		return filepath.Join(dir, "memory")
	}
	return ""
}

func openMemoryStore(dir string) *appmemory.Store {
	store := appmemory.NewStore(dir,
		filepath.Join(dir, "MEMORY.md"),
		filepath.Join(dir, time.Now().Format("2006-01-02")+".md"),
		filepath.Join(dir, time.Now().AddDate(0, 0, -1).Format("2006-01-02")+".md"),
	)
	_ = store.Migrate()
	return store
}

func sameMemoryPath(left, right string) bool {
	if strings.TrimSpace(left) == "" || strings.TrimSpace(right) == "" {
		return false
	}
	return filepath.Clean(left) == filepath.Clean(right)
}

// loadMCPConfig reads the local MCP configuration without making network requests.
func (factory Factory) loadMCPConfig() mcp.Config {
	paths := append([]string(nil), factory.MCPConfigPaths...)
	if len(paths) == 0 && strings.TrimSpace(factory.MCPConfigPath) != "" {
		paths = append(paths, factory.MCPConfigPath)
	}
	cfg, err := mcp.LoadMergedConfig(paths, factory.Getenv)
	if err != nil {
		factory.logf("[MCP] failed to load config: %v\n", err)
		return mcp.Config{}
	}
	return cfg
}

func (factory Factory) discoverMCPTools(ctx context.Context) ([]tools.Definition, map[string]tools.Function) {
	cfg := factory.loadMCPConfig()
	if !cfg.HasEnabledServers() {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, mcpDiscoveryTimeout)
	defer cancel()
	return mcp.DiscoverWithStatus(ctx, cfg, factory.Getenv, factory.MCPHTTPClient, factory.logf, factory.MCPReport)
}

func (factory Factory) logf(format string, args ...any) {
	if factory.LogWriter == nil {
		return
	}
	fmt.Fprintf(factory.LogWriter, format, args...)
}
