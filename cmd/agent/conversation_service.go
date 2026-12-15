package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/extagent"
	"bqagent/internal/globalconfig"
	appruntime "bqagent/internal/runtime"
	appserver "bqagent/internal/server"
	"bqagent/internal/session"
	"bqagent/internal/subagent"
	"bqagent/internal/workspace"
)

func newConversationService(ctx context.Context, getenv func(string) string, ws *workspace.Workspace, systemPrompt string, statusWriter io.Writer) (*appserver.Service, *extagent.Broker) {
	return buildConversationService(ctx, getenv, ws, systemPrompt, statusWriter, true)
}

func buildConversationService(ctx context.Context, getenv func(string) string, ws *workspace.Workspace, systemPrompt string, statusWriter io.Writer, interactive bool) (*appserver.ConversationService, *extagent.Broker) {
	var externalBroker *extagent.Broker
	diagnostics := workspaceDoctor(ws, getenv, func() ([]extagent.DetectionStatus, bool) { return externalBroker.DetectionSnapshot() })
	runtimeConfig := runtimeConfigFromSources(getenv, ws.AgentDir())
	factory := appruntime.Factory{
		Config:          runtimeConfig,
		WorkspaceRoot:   ws.Root,
		AgentDir:        ws.AgentDir(),
		MemoryDir:       ws.WorkspaceMemoryDir(),
		GlobalMemoryDir: ws.GlobalMemoryDir(),
		Getenv:          getenv,
		MCPConfigPaths:  ws.MCPConfigPaths(),
		MCPReport:       diagnostics.RecordMCP,
		LogWriter:       statusWriter,
	}
	var runtime appruntime.Runtime
	if interactive {
		runtime = factory.BuildBackground(ctx)
	} else {
		runtime = factory.Build(ctx)
	}

	externalConfig := extagent.ConfigFromEnv(getenv, ws.Root)
	newBroker := extagent.NewLazyBroker
	if interactive {
		newBroker = extagent.NewDetectingBroker
		if statusWriter != nil {
			fmt.Fprintln(statusWriter, "external-agent detection=background")
		}
	}
	externalBroker = newBroker(ctx, extagent.NewStateStore(ws.Root, session.Options{AgentDir: ws.AgentDir()}), externalConfig, nil, func(detections map[extagent.AgentName]extagent.DetectionResult) {
		if statusWriter != nil {
			for _, status := range extagent.FormatStatuses(detections) {
				log.Printf("external-agent %s", status)
			}
		}
	})
	// A short-lived CLI must not adopt pending workers from another process.
	var subagentManager *subagent.Manager
	if interactive {
		subagentManager = subagent.NewManager(ws.Root, externalBroker, runtime.RunTraceEnabled)
	} else {
		subagentManager = subagent.NewOneShotManager(ws.Root, externalBroker, runtime.RunTraceEnabled)
	}

	service := appserver.NewConversationService(appserver.ServiceOptions{
		ProviderID:        runtimeConfig.ProviderID,
		MCP:               runtime.MCP,
		Doctor:            diagnostics,
		WorkspaceRoot:     ws.Root,
		AgentDir:          ws.AgentDir(),
		Client:            runtime.Client,
		ClientOptions:     &runtime.ClientOptions,
		APIType:           runtime.APIType,
		Model:             runtime.Model,
		Models:            runtime.Models,
		ModelDisplayNames: runtimeConfig.ModelDisplayNames,
		DefaultMaxTurns:   runtime.MaxIterations,
		SystemPrompt:      systemPrompt,
		PromptSectionsBuilder: func() (workspace.PromptSections, error) {
			return ws.BuildPromptSections("")
		},
		ToolDefinitions:           runtime.Catalog.Definitions(),
		Functions:                 runtime.Catalog.Registry(),
		ExternalBroker:            externalBroker,
		GroupExternalAgentTimeout: groupExternalAgentTimeoutFromEnv(getenv),
		Context:                   runtime.Context,
		BashJobs:                  runtime.BashJobs,
		InvestigationRoundLimit:   runtime.InvestigationRoundLimit,
		RunTraceEnabled:           runtime.RunTraceEnabled,
		TaskToolEnabled:           runtime.TaskToolEnabled,
		DeliveryReviewEnabled:     runtime.DeliveryReviewEnabled,
		SessionOptions:            &runtime.SessionOptions,
		Subagents:                 subagentManager,
		MemoryStore:               runtime.Memory,
		GlobalMemoryStore:         runtime.GlobalMemory,
	})
	return service, externalBroker
}

func groupExternalAgentTimeoutFromEnv(getenv func(string) string) time.Duration {
	const fallback = 10 * time.Minute
	if getenv == nil {
		return fallback
	}
	raw := strings.TrimSpace(getenv("GROUP_EXTERNAL_AGENT_TIMEOUT"))
	if raw == "" {
		return fallback
	}
	timeout, err := time.ParseDuration(raw)
	if err != nil || timeout <= 0 {
		return fallback
	}
	return timeout
}

func runtimeConfigFromSources(getenv func(string) string, agentDir string) appruntime.Config {
	config := appruntime.ConfigFromEnv(getenv)
	if magpie, err := globalconfig.LoadMagpie(agentDir); err == nil && magpie != nil {
		config.ProviderID = "magpie"
		config.APIType = agent.APITypeOpenAIResponse
		config.APIKey = magpie.APIKey
		config.BaseURL = magpie.BaseURL
		config.Model = magpie.Model
		config.Models = magpie.Models
		config.ModelDisplayNames = magpie.ModelDisplayNames
		return config
	}
	store := globalconfig.NewStore(agentDir)
	saved, err := store.Load()
	if err != nil || strings.TrimSpace(saved.ActiveProvider) == "" {
		return config
	}
	for _, provider := range saved.Providers {
		if provider.ID != saved.ActiveProvider {
			continue
		}
		apiKey, decryptErr := store.DecryptAPIKey(provider.APIKey)
		if decryptErr != nil {
			return config
		}
		config.APIType = agent.NormalizeAPIType(provider.APIType)
		config.ProviderID = provider.ID
		config.APIKey = apiKey
		config.BaseURL = provider.BaseURL
		config.Model = provider.DefaultModel
		config.Models = append([]string(nil), provider.Models...)
		config.ModelDisplayNames = provider.ModelDisplayNames.ForModels(provider.Models)
		return config
	}
	return config
}
