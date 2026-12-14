package server

import (
	"strings"

	"bqagent/internal/agent"
	appruntime "bqagent/internal/runtime"
	"bqagent/internal/session"
	"bqagent/internal/workspace"
)

func (service *Service) currentSystemPrompt(query string, model string) (string, error) {
	stablePrompt, initialSessionContext, err := service.currentPromptSnapshot(model)
	if err != nil {
		return "", err
	}
	sessionContext, err := service.currentSessionContext(query, initialSessionContext)
	if err != nil {
		return "", err
	}
	return agent.NewFrozenPromptSnapshot(stablePrompt.Stable, sessionContext).Combined(), nil
}

func (service *Service) currentPromptSnapshot(model string) (agent.PromptSnapshot, string, error) {
	service = service.withLLMSnapshot()
	if service == nil {
		return agent.PromptSnapshot{}, "", nil
	}
	sections := workspace.PromptSections{Stable: service.systemPrompt}
	if service.promptSectionsBuilder != nil {
		built, err := service.promptSectionsBuilder()
		if err != nil {
			return agent.PromptSnapshot{}, "", err
		}
		sections = built
	} else if service.systemPromptBuilder != nil {
		built, err := service.systemPromptBuilder()
		if err != nil {
			return agent.PromptSnapshot{}, "", err
		}
		sections.Stable = built
	}
	return agent.NewPromptSnapshot(sections.Stable, "", model, service.apiType), sections.SessionContext, nil
}

func (service *Service) currentSessionContext(query string, initial string) (string, error) {
	return appruntime.SessionContext(query, initial, service.globalMemoryStore, service.memoryStore), nil
}

type RuntimeLLMInfo struct {
	ProviderID       string        `json:"provider_id,omitempty"`
	APIType          agent.APIType `json:"api_type"`
	Model            string        `json:"model"`
	ModelDisplayName string        `json:"model_display_name"`
	Mode             ChatMode      `json:"mode"`
}

func (service *Service) RuntimeLLMInfo() RuntimeLLMInfo {
	service = service.withLLMSnapshot()
	if service == nil {
		return RuntimeLLMInfo{}
	}
	return RuntimeLLMInfo{ProviderID: service.providerID, APIType: service.apiType, Model: service.model, ModelDisplayName: service.ModelDisplayName(service.model), Mode: ChatModeRun}
}

func (service *Service) RuntimeLLMInfoForSession(sessionID string) RuntimeLLMInfo {
	service = service.withLLMSnapshot()
	info := service.RuntimeLLMInfo()
	if service == nil || strings.TrimSpace(sessionID) == "" {
		return info
	}
	canonicalID, err := session.CanonicalID(sessionID)
	if err != nil {
		return info
	}
	unlock := service.locker.Lock(canonicalID)
	defer unlock()
	savedSession, err := service.store.Open(canonicalID)
	if err == nil {
		info.Model = service.effectiveModel(savedSession)
		info.ModelDisplayName = service.ModelDisplayName(info.Model)
		info.Mode = storedChatMode(savedSession.Meta().CurrentMode)
	}
	return info
}
