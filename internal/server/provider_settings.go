package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/globalconfig"
	"bqagent/internal/modelcatalog"
	appruntime "bqagent/internal/runtime"
	"bqagent/internal/session"
)

const maxProviderModelsResponseBytes = 2 << 20

type providerView struct {
	ManagedBy         string             `json:"managed_by,omitempty"`
	ID                string             `json:"id"`
	Name              string             `json:"name"`
	APIType           string             `json:"api_type"`
	BaseURL           string             `json:"base_url,omitempty"`
	Models            []string           `json:"models"`
	ModelDisplayNames modelcatalog.Names `json:"model_display_names,omitempty"`
	DefaultModel      string             `json:"default_model"`
	APIKeyConfigured  bool               `json:"api_key_configured"`
}

type providerSettingsResponse struct {
	ActiveProvider string         `json:"active_provider"`
	Providers      []providerView `json:"providers"`
}

type providerInput struct {
	ID                string             `json:"id"`
	Name              string             `json:"name"`
	APIType           string             `json:"api_type"`
	BaseURL           string             `json:"base_url"`
	Models            []string           `json:"models"`
	ModelDisplayNames modelcatalog.Names `json:"model_display_names,omitempty"`
	DefaultModel      string             `json:"default_model"`
	APIKey            string             `json:"api_key"`
}

type providerSettingsInput struct {
	ActiveProvider string          `json:"active_provider"`
	Providers      []providerInput `json:"providers"`
}

func (handler *handler) handleProviders(writer http.ResponseWriter, request *http.Request) {
	if handler.providers == nil {
		writeError(writer, http.StatusServiceUnavailable, chatResponse{Error: "provider settings unavailable"})
		return
	}
	service, releaseWorkspace, err := handler.serviceForWorkspace(request.Context(), request.URL.Query().Get("workspace_id"))
	if err != nil {
		writeWorkspaceError(writer, err)
		return
	}
	defer releaseWorkspace()
	var input providerSettingsInput
	if request.Method == http.MethodPut {
		if err := decodeProviderJSON(writer, request, &input); err != nil {
			writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
			return
		}
	}
	handler.providerMu.Lock()
	defer handler.providerMu.Unlock()
	if err := request.Context().Err(); err != nil {
		writeWorkspaceError(writer, err)
		return
	}
	magpie, err := globalconfig.LoadMagpie(filepath.Dir(handler.providers.Path()))
	if err != nil {
		writeError(writer, http.StatusInternalServerError, chatResponse{Error: err.Error()})
		return
	}
	switch request.Method {
	case http.MethodGet:
		config, err := handler.providers.Load()
		if err != nil {
			writeError(writer, http.StatusInternalServerError, chatResponse{Error: err.Error()})
			return
		}
		writeJSON(writer, http.StatusOK, runtimeProviderResponse(config, service, magpie))
	case http.MethodPut:
		useMagpie := magpie != nil && input.ActiveProvider == "magpie"
		if magpie != nil {
			for _, provider := range input.Providers {
				if strings.TrimSpace(provider.ID) == "magpie" {
					writeError(writer, http.StatusBadRequest, chatResponse{Error: "Magpie 连接由 Magpie 管理，不能在此修改"})
					return
				}
			}
		}
		config, err := handler.providers.UpdateProviders(func(active *string, providers *[]globalconfig.Provider) error {
			// An external connection is never copied into the encrypted provider store.
			// Keep any pre-existing ordinary provider with the same reserved ID.
			if magpie != nil {
				for _, provider := range *providers {
					if provider.ID == "magpie" {
						input.Providers = append(input.Providers, providerInput{ID: provider.ID, Name: provider.Name, APIType: provider.APIType, BaseURL: provider.BaseURL, Models: provider.Models, ModelDisplayNames: provider.ModelDisplayNames, DefaultModel: provider.DefaultModel})
					}
				}
			}
			if useMagpie {
				input.ActiveProvider = ""
				for _, provider := range input.Providers {
					if input.ActiveProvider == "" || provider.ID == *active {
						input.ActiveProvider = provider.ID
					}
				}
			}
			updated, err := handler.buildProviderConfig(input, globalconfig.Config{ActiveProvider: *active, Providers: *providers})
			if err != nil {
				return err
			}
			*active, *providers = updated.ActiveProvider, updated.Providers
			return nil
		})
		if err != nil {
			writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
			return
		}
		if useMagpie {
			model := magpie.Model
			if info := service.RuntimeLLMInfo(); info.ProviderID == "magpie" && slices.Contains(magpie.Models, info.Model) {
				model = info.Model
			}
			applyMagpieProvider(service, magpie, model)
		} else if err := handler.applyProvider(service, config); err != nil {
			writeError(writer, http.StatusInternalServerError, chatResponse{Error: err.Error()})
			return
		}
		writeJSON(writer, http.StatusOK, runtimeProviderResponse(config, service, magpie))
	default:
		writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
	}
}

func (handler *handler) handleProviderSelection(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
		return
	}
	if handler.providers == nil {
		writeError(writer, http.StatusServiceUnavailable, chatResponse{Error: "provider settings unavailable"})
		return
	}
	var selection struct {
		ProviderID string `json:"provider_id"`
		Model      string `json:"model"`
		SessionID  string `json:"session_id"`
	}
	if err := decodeProviderJSON(writer, request, &selection); err != nil {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
		return
	}
	ctx := request.Context()
	service, releaseWorkspace, err := handler.serviceForWorkspace(ctx, request.URL.Query().Get("workspace_id"))
	if err != nil {
		writeWorkspaceError(writer, err)
		return
	}
	defer releaseWorkspace()
	var saved *session.Session
	if strings.TrimSpace(selection.SessionID) != "" {
		var release func()
		saved, release, err = appruntime.AcquireSession(ctx, service.store, selection.SessionID, service.locker)
		if err != nil {
			if ctx.Err() != nil {
				writeWorkspaceError(writer, ctx.Err())
			} else {
				writeError(writer, http.StatusBadRequest, chatResponse{Error: fmt.Sprintf("apply session model: %v", err)})
			}
			return
		}
		defer release()
	}
	finish := func() {
		info := service.RuntimeLLMInfo()
		if saved != nil {
			if err := saved.SetCurrentModel(selection.Model); err != nil {
				writeError(writer, http.StatusBadRequest, chatResponse{Error: fmt.Sprintf("apply session model: %v", err)})
				return
			}
			info.Mode = storedChatMode(saved.Meta().CurrentMode)
		}
		writeJSON(writer, http.StatusOK, info)
	}
	handler.providerMu.Lock()
	defer handler.providerMu.Unlock()
	if ctx.Err() != nil {
		writeWorkspaceError(writer, ctx.Err())
		return
	}
	if selection.ProviderID == "magpie" {
		magpie, err := globalconfig.LoadMagpie(filepath.Dir(handler.providers.Path()))
		if err != nil {
			writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
			return
		}
		if magpie != nil {
			if !slices.Contains(magpie.Models, selection.Model) {
				writeError(writer, http.StatusBadRequest, chatResponse{Error: "unknown Magpie model"})
				return
			}
			applyMagpieProvider(service, magpie, selection.Model)
			finish()
			return
		}
	}
	config, err := handler.providers.UpdateProviders(func(active *string, providers *[]globalconfig.Provider) error {
		found := false
		for index := range *providers {
			provider := &(*providers)[index]
			if provider.ID != selection.ProviderID {
				continue
			}
			for _, model := range provider.Models {
				if model == selection.Model {
					provider.DefaultModel = model
					found = true
					break
				}
			}
		}
		if !found {
			return fmt.Errorf("unknown provider or model")
		}
		*active = selection.ProviderID
		return nil
	})
	if err != nil {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
		return
	}
	if err := handler.applyProvider(service, config); err != nil {
		writeError(writer, http.StatusInternalServerError, chatResponse{Error: "apply provider failed"})
		return
	}
	finish()
}

func (handler *handler) handleProviderModels(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
		return
	}
	if handler.providers == nil {
		writeError(writer, http.StatusServiceUnavailable, chatResponse{Error: "provider settings unavailable"})
		return
	}
	var input struct {
		ProviderID string `json:"provider_id"`
		APIType    string `json:"api_type"`
		BaseURL    string `json:"base_url"`
		APIKey     string `json:"api_key"`
	}
	if err := decodeProviderJSON(writer, request, &input); err != nil {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
		return
	}
	apiKey := strings.TrimSpace(input.APIKey)
	apiType := string(agent.NormalizeAPIType(input.APIType))
	baseURL := strings.TrimSpace(input.BaseURL)
	if apiKey == "" && strings.TrimSpace(input.ProviderID) != "" {
		handler.providerMu.Lock()
		config, err := handler.providers.Load()
		if err == nil {
			for _, provider := range config.Providers {
				if provider.ID == input.ProviderID {
					apiKey, err = handler.providers.DecryptAPIKey(provider.APIKey)
					// Never combine a persisted secret with a caller-controlled URL:
					// otherwise this endpoint could be used to exfiltrate the key.
					baseURL = provider.BaseURL
					apiType = provider.APIType
					break
				}
			}
		}
		handler.providerMu.Unlock()
		if err != nil {
			writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
			return
		}
	}
	models, err := FetchProviderModels(request.Context(), apiType, baseURL, apiKey)
	if err != nil {
		writeError(writer, http.StatusBadGateway, chatResponse{Error: err.Error()})
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"models": models})
}

// FetchProviderModels returns model IDs and display names exposed by an OpenAI-compatible or
// Anthropic-compatible Provider. Interactive clients share this implementation
// so model discovery behaves the same in the WebUI and TUI.
func FetchProviderModels(ctx context.Context, apiType, baseURL, apiKey string) ([]modelcatalog.Model, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("API Key 未配置")
	}
	if strings.TrimSpace(baseURL) == "" {
		if agent.NormalizeAPIType(apiType) == agent.APITypeAnthropic {
			baseURL = "https://api.anthropic.com/v1"
		} else {
			baseURL = "https://api.openai.com/v1"
		}
	}
	parsed, err := url.Parse(strings.TrimRight(baseURL, "/") + "/models")
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("无效的 Provider API 地址")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if agent.NormalizeAPIType(apiType) == agent.APITypeAnthropic {
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("获取模型失败: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxProviderModelsResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxProviderModelsResponseBytes {
		return nil, fmt.Errorf("模型列表响应过大")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("Provider 返回 HTTP %d", response.StatusCode)
	}
	models, err := parseProviderModels(body)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("Provider 未返回可用模型")
	}
	return models, nil
}

func (handler *handler) buildProviderConfig(input providerSettingsInput, existing globalconfig.Config) (globalconfig.Config, error) {
	secrets := map[string]globalconfig.Secret{}
	for _, provider := range existing.Providers {
		secrets[provider.ID] = provider.APIKey
	}
	config := globalconfig.Config{ActiveProvider: strings.TrimSpace(input.ActiveProvider), Providers: make([]globalconfig.Provider, 0, len(input.Providers))}
	for _, value := range input.Providers {
		secret := secrets[strings.TrimSpace(value.ID)]
		if strings.TrimSpace(value.APIKey) != "" {
			var err error
			secret, err = handler.providers.EncryptAPIKey(value.APIKey)
			if err != nil {
				return globalconfig.Config{}, err
			}
		}
		models := cleanModels(value.Models)
		config.Providers = append(config.Providers, globalconfig.Provider{ID: strings.TrimSpace(value.ID), Name: strings.TrimSpace(value.Name), APIType: string(agent.NormalizeAPIType(value.APIType)), BaseURL: strings.TrimSpace(value.BaseURL), Models: models, ModelDisplayNames: value.ModelDisplayNames.ForModels(models), DefaultModel: strings.TrimSpace(value.DefaultModel), APIKey: secret})
	}
	return config, nil
}

func (handler *handler) applySavedProvider(service *Service) {
	if magpie, err := globalconfig.LoadMagpie(service.agentDir); err == nil && magpie != nil {
		applyMagpieProvider(service, magpie, magpie.Model)
		return
	}
	config, err := handler.providers.Load()
	if err == nil {
		_ = handler.applyProvider(service, config)
	}
}

func (handler *handler) applyProvider(service *Service, config globalconfig.Config) error {
	for _, provider := range config.Providers {
		if provider.ID != config.ActiveProvider {
			continue
		}
		apiKey, err := handler.providers.DecryptAPIKey(provider.APIKey)
		if err != nil {
			return err
		}
		service.ConfigureLLM(provider.ID, agent.NormalizeAPIType(provider.APIType), apiKey, provider.BaseURL, provider.DefaultModel, provider.Models, provider.ModelDisplayNames)
		return nil
	}
	return nil
}

func providerResponse(config globalconfig.Config) providerSettingsResponse {
	response := providerSettingsResponse{ActiveProvider: config.ActiveProvider, Providers: make([]providerView, 0, len(config.Providers))}
	for _, provider := range config.Providers {
		response.Providers = append(response.Providers, providerView{ID: provider.ID, Name: provider.Name, APIType: provider.APIType, BaseURL: provider.BaseURL, Models: append([]string(nil), provider.Models...), ModelDisplayNames: provider.ModelDisplayNames.ForModels(provider.Models), DefaultModel: provider.DefaultModel, APIKeyConfigured: provider.APIKey.Ciphertext != ""})
	}
	return response
}

func cleanModels(values []string) []string {
	models := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && !seen[value] {
			seen[value] = true
			models = append(models, value)
		}
	}
	return models
}

func decodeProviderJSON(writer http.ResponseWriter, request *http.Request, target any) error {
	request.Body = http.MaxBytesReader(writer, request.Body, maxRequestBodySize)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid provider settings: %w", err)
	}
	return nil
}

func parseProviderModels(body []byte) ([]modelcatalog.Model, error) {
	var payload struct {
		Data   []modelcatalog.Model `json:"data"`
		Models []modelcatalog.Model `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("解析模型列表失败: %w", err)
	}
	seen := map[string]int{}
	models := make([]modelcatalog.Model, 0, len(payload.Data)+len(payload.Models))
	for _, item := range append(payload.Data, payload.Models...) {
		item.ID = strings.TrimSpace(item.ID)
		item.DisplayName = strings.TrimSpace(item.DisplayName)
		if item.ID == "" {
			continue
		}
		if index, ok := seen[item.ID]; ok {
			if models[index].DisplayName == "" {
				models[index].DisplayName = item.DisplayName
			}
			continue
		}
		seen[item.ID] = len(models)
		models = append(models, item)
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models, nil
}

// Magpie owns its connection file. WebUI model choices affect this server only;
// restarting restores the default selected in Magpie.
func applyMagpieProvider(service *Service, magpie *globalconfig.MagpieConfig, model string) {
	service.ConfigureLLM("magpie", agent.APITypeOpenAIResponse, magpie.APIKey, magpie.BaseURL, model, magpie.Models, magpie.ModelDisplayNames)
}

func runtimeProviderResponse(config globalconfig.Config, service *Service, magpie *globalconfig.MagpieConfig) providerSettingsResponse {
	response := providerResponse(config)
	if magpie != nil {
		response.Providers = slices.DeleteFunc(response.Providers, func(provider providerView) bool { return provider.ID == "magpie" })
		response.Providers = append(response.Providers, providerView{
			ID: "magpie", Name: "Magpie", ManagedBy: "magpie", APIType: string(agent.APITypeOpenAIResponse),
			BaseURL: magpie.BaseURL, Models: magpie.Models, ModelDisplayNames: magpie.ModelDisplayNames,
			DefaultModel: magpie.Model, APIKeyConfigured: true,
		})
	}
	info := service.RuntimeLLMInfo()
	for index := range response.Providers {
		provider := &response.Providers[index]
		if provider.ID == info.ProviderID {
			response.ActiveProvider = info.ProviderID
			if slices.Contains(provider.Models, info.Model) {
				provider.DefaultModel = info.Model
			}
		}
	}
	return response
}
