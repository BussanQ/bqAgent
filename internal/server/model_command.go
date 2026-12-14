package server

import (
	appruntime "bqagent/internal/runtime"
	"context"
	"fmt"
	"strings"

	"bqagent/internal/session"
)

type configuredModel struct {
	Alias string
	ID    string
}

// ModelOption is a read-only model choice exposed to interactive clients.
type ModelOption struct {
	DisplayName string
	Alias       string
	ID          string
}

// ModelOptions returns a copy of the configured switchable model list.
func (service *Service) ModelOptions() []ModelOption {
	service = service.withLLMSnapshot()
	options := make([]ModelOption, 0, len(service.models)+1)
	options = append(options, ModelOption{Alias: "default", ID: service.model, DisplayName: service.ModelDisplayName(service.model)})
	for _, model := range service.models {
		options = append(options, ModelOption{Alias: model.Alias, ID: model.ID, DisplayName: service.ModelDisplayName(model.ID)})
	}
	return options
}

func parseConfiguredModels(values []string) []configuredModel {
	models := make([]configuredModel, 0, len(values))
	seenAliases := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		alias := value
		modelID := value
		if left, right, ok := strings.Cut(value, "="); ok {
			alias = strings.TrimSpace(left)
			modelID = strings.TrimSpace(right)
		}
		if alias == "" || modelID == "" || strings.EqualFold(alias, "default") {
			continue
		}
		key := strings.ToLower(alias)
		if _, exists := seenAliases[key]; exists {
			continue
		}
		seenAliases[key] = struct{}{}
		models = append(models, configuredModel{Alias: alias, ID: modelID})
	}
	return models
}

func (service *Service) resolveConfiguredModel(input string) (string, bool) {
	service = service.withLLMSnapshot()
	input = strings.TrimSpace(input)
	for _, model := range service.models {
		if strings.EqualFold(input, model.Alias) || input == model.ID {
			return model.ID, true
		}
	}
	return "", false
}

func (service *Service) effectiveModel(savedSession *session.Session) string {
	service = service.withLLMSnapshot()
	if savedSession != nil {
		if current := strings.TrimSpace(savedSession.Meta().CurrentModel); current != "" {
			return current
		}
	}
	return service.model
}

func (service *Service) modelIsConfigured(modelID string) bool {
	service = service.withLLMSnapshot()
	for _, model := range service.models {
		if model.ID == modelID {
			return true
		}
	}
	return false
}

// SelectSessionModel retains the synchronous API for existing clients.
func (service *Service) SelectSessionModel(sessionID, model string) error {
	return service.SelectSessionModelContext(context.Background(), sessionID, model)
}

// SelectSessionModelContext serializes changes with turns and honors a
// cancelled transport while it waits. A restored model remains selectable
// even after it disappears from the current configuration.
func (service *Service) SelectSessionModelContext(ctx context.Context, sessionID, model string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	saved, release, err := appruntime.AcquireSession(ctx, service.store, sessionID, service.locker)
	if err != nil {
		return err
	}
	defer release()
	service = service.withLLMSnapshot()
	id, ok := service.resolveConfiguredModel(model)
	if !ok {
		if model == service.effectiveModel(saved) {
			return nil
		}
		if model != service.model {
			return fmt.Errorf("unknown model %q", model)
		}
		id = model
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return saved.SetCurrentModel(id)
}

func (service *Service) handleModelCommand(message string, savedSession *session.Session) (string, bool, error) {
	service = service.withLLMSnapshot()
	fields := strings.Fields(strings.TrimSpace(message))
	if len(fields) == 0 || !strings.EqualFold(fields[0], "/model") {
		return "", false, nil
	}
	if len(fields) > 2 {
		return "", true, fmt.Errorf("用法：/model、/model <名称或别名>、/model default")
	}
	if len(fields) == 1 {
		if len(service.models) == 0 {
			return "", true, fmt.Errorf("未配置可切换模型，请通过 LLM_MODELS 预先配置模型列表")
		}
		current := service.effectiveModel(savedSession)
		var reply strings.Builder
		fmt.Fprintf(&reply, "当前模型：%s\n默认模型：%s\n可用模型：\n", service.ModelDisplayName(current), service.ModelDisplayName(service.model))
		for _, model := range service.models {
			if model.Alias == model.ID {
				fmt.Fprintf(&reply, "- %s\n", service.ModelDisplayName(model.ID))
			} else {
				fmt.Fprintf(&reply, "- %s = %s\n", model.Alias, service.ModelDisplayName(model.ID))
			}
		}
		if current != service.model && !service.modelIsConfigured(current) {
			reply.WriteString("\n当前会话保存的模型不在现有 LLM_MODELS 中，但仍将继续使用。\n")
		}
		reply.WriteString("\n使用 /model <名称或别名> 切换，/model default 恢复默认模型。")
		return reply.String(), true, nil
	}
	if savedSession == nil {
		return "", true, fmt.Errorf("session is required")
	}
	selection := fields[1]
	if strings.EqualFold(selection, "default") {
		if err := savedSession.SetCurrentModel(""); err != nil {
			return "", true, err
		}
		return fmt.Sprintf("已恢复默认模型：%s", service.ModelDisplayName(service.model)), true, nil
	}
	if len(service.models) == 0 {
		return "", true, fmt.Errorf("未配置可切换模型，请通过 LLM_MODELS 预先配置模型列表")
	}
	modelID, ok := service.resolveConfiguredModel(selection)
	if !ok {
		return "", true, fmt.Errorf("未知模型 %q，请使用 /model 查看可用模型", selection)
	}
	if err := savedSession.SetCurrentModel(modelID); err != nil {
		return "", true, err
	}
	return fmt.Sprintf("已切换当前会话模型：%s", service.ModelDisplayName(modelID)), true, nil
}

// ModelDisplayName resolves a label within the active provider only.
func (service *Service) ModelDisplayName(id string) string {
	service = service.withLLMSnapshot()
	return service.modelDisplayNames.Name(id)
}
