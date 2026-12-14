package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/extagent"
	"bqagent/internal/globalconfig"
	"bqagent/internal/session"
	"bqagent/internal/turn"
	"bqagent/internal/version"
)

const (
	maxRequestBodySize = 1 << 20
	requestTimeout     = 2 * time.Minute
)

type HandlerOptions struct {
	Service    *Service
	Workspaces *WorkspaceRegistry
	Channels   []Channel
}

type handler struct {
	channels   []Channel
	service    *Service
	workspaces *WorkspaceRegistry
	providers  *globalconfig.Store
	providerMu sync.Mutex
	auth       *webUIAuth
}

type chatResponse struct {
	TurnID             string           `json:"turn_id,omitempty"`
	Outcome            *turn.Outcome    `json:"outcome,omitempty"`
	SessionID          string           `json:"session_id,omitempty"`
	RunID              string           `json:"run_id,omitempty"`
	Reply              string           `json:"reply,omitempty"`
	ReplyKind          string           `json:"reply_kind,omitempty"`
	ServerChanResponse string           `json:"serverchan_response,omitempty"`
	Error              string           `json:"error,omitempty"`
	ConversationType   ConversationType `json:"conversation_type,omitempty"`
}

type acpPermissionResponseRequest struct {
	Answers     []extagent.QuestionAnswer `json:"answers,omitempty"`
	Value       *string                   `json:"value,omitempty"`
	WorkspaceID string                    `json:"workspace_id,omitempty"`
	RequestID   string                    `json:"request_id"`
	OptionID    string                    `json:"option_id"`
}

type statusResponse struct {
	Version string         `json:"version"`
	Status  string         `json:"status"`
	LLM     RuntimeLLMInfo `json:"llm"`
}

func NewHandler(options HandlerOptions) http.Handler {
	handler := &handler{service: options.Service, workspaces: options.Workspaces, channels: options.Channels}
	if options.Service != nil && strings.TrimSpace(options.Service.agentDir) != "" {
		handler.providers = globalconfig.NewStore(options.Service.agentDir)
		handler.applySavedProvider(options.Service)
	}
	handler.auth = loadWebUIAuth(handler.providers)
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handler.handleHealth)
	mux.HandleFunc("/readyz", handler.handleReadiness)
	mux.HandleFunc("/api/v1/webui/doctor", handler.handleDoctor)
	mux.HandleFunc("/api/v1/webui/auth", handler.auth.handle)
	mux.HandleFunc("/api/v1/webui/password", handler.handleChangePassword)
	mux.HandleFunc("/api/v1/status", handler.handleStatus)
	mux.HandleFunc("/api/v1/webui/commands", handler.handleWebUICommands)
	mux.HandleFunc("/api/v1/webui/providers", handler.handleProviders)
	mux.HandleFunc("/api/v1/webui/provider-selection", handler.handleProviderSelection)
	mux.HandleFunc("/api/v1/webui/provider-models", handler.handleProviderModels)
	mux.HandleFunc("/api/v1/webui/conversations", handler.handleConversations)
	mux.HandleFunc("/api/v1/webui/conversations/", handler.handleConversationHistory)
	mux.HandleFunc("/api/v1/webui/group/participants", handler.handleGroupParticipants)
	mux.HandleFunc("/api/v1/webui/acp/permissions", handler.handleACPPermissionResponse)
	mux.HandleFunc("/api/v1/chat", handler.handleChat)
	mux.HandleFunc("/api/v1/chat/stop", handler.handleStopTurn)
	mux.HandleFunc("/api/v1/chat/input", handler.handleTurnInput)
	mux.HandleFunc("/api/v1/runs/", handler.handleRun)
	for _, channel := range options.Channels {
		if channel == nil || !channel.Enabled() {
			continue
		}
		channel.RegisterRoutes(mux)
	}
	return withRequestLogging(handler.auth.protect(mux))
}

func (handler *handler) handleACPPermissionResponse(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
		return
	}
	request.Body = http.MaxBytesReader(writer, request.Body, 64<<10)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	var payload acpPermissionResponseRequest
	if err := decoder.Decode(&payload); err != nil {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: "invalid JSON request: " + err.Error()})
		return
	}
	if strings.TrimSpace(payload.RequestID) == "" || strings.TrimSpace(payload.OptionID) == "" {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: "request_id and option_id are required"})
		return
	}
	service, releaseWorkspace, err := handler.serviceForWorkspace(request.Context(), payload.WorkspaceID)
	if err != nil {
		writeWorkspaceError(writer, err)
		return
	}
	defer releaseWorkspace()
	if err := service.externalBroker.RespondPromptWithAnswers(payload.RequestID, payload.OptionID, payload.Value, payload.Answers); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, extagent.ErrPermissionNotFound) {
			status = http.StatusGone
		}
		writeError(writer, status, chatResponse{Error: err.Error()})
		return
	}
	writeJSON(writer, http.StatusOK, map[string]bool{"accepted": true})
}

func (handler *handler) serviceForWorkspace(ctx context.Context, workspaceID string) (*Service, func(), error) {
	if handler == nil || handler.service == nil {
		return nil, nil, fmt.Errorf("service is unavailable")
	}
	if handler.workspaces == nil || strings.TrimSpace(workspaceID) == "" {
		return handler.service, func() {}, nil
	}
	service, _, release, err := handler.workspaces.Acquire(ctx, workspaceID)
	return service, release, err
}

func writeWorkspaceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusRequestTimeout, chatResponse{Error: err.Error()})
	case errors.Is(err, os.ErrNotExist):
		writeError(w, http.StatusNotFound, chatResponse{Error: "workspace not found"})
	default:
		writeError(w, http.StatusServiceUnavailable, chatResponse{Error: "workspace unavailable"})
	}
}

type responseRecorder struct {
	http.ResponseWriter
	statusCode int
}

func (recorder *responseRecorder) WriteHeader(statusCode int) {
	recorder.statusCode = statusCode
	recorder.ResponseWriter.WriteHeader(statusCode)
}

// Flush keeps streaming (SSE) handlers working through the logging wrapper:
// embedding the ResponseWriter interface does not promote the underlying
// Flusher, so we delegate explicitly when the wrapped writer supports it.
func (recorder *responseRecorder) Flush() {
	if flusher, ok := recorder.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func withRequestLogging(next http.Handler) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			http.NotFound(writer, request)
		})
	}

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		startedAt := time.Now()
		recorder := &responseRecorder{ResponseWriter: writer, statusCode: http.StatusOK}
		next.ServeHTTP(recorder, request)
		log.Printf("%s %s %d %s remote=%s", request.Method, request.URL.Path, recorder.statusCode, time.Since(startedAt).Round(time.Millisecond), request.RemoteAddr)
	})
}

func (handler *handler) handleHealth(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
		return
	}
	writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
}

func (handler *handler) handleStatus(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
		return
	}
	service, releaseWorkspace, err := handler.serviceForWorkspace(request.Context(), request.URL.Query().Get("workspace_id"))
	if err != nil {
		writeWorkspaceError(writer, err)
		return
	}
	defer releaseWorkspace()
	sessionID := request.URL.Query().Get("session_id")
	writeJSON(writer, http.StatusOK, statusResponse{Status: "ok", Version: version.String(), LLM: service.RuntimeLLMInfoForSession(sessionID)})
}

func (handler *handler) handleChat(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
		return
	}

	values, err := readValues(writer, request)
	if err != nil {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
		return
	}
	turnRequest, err := parseTurnRequest(values)
	if err != nil {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(request.Context(), requestTimeout)
	defer cancel()

	response, err := handler.service.HandleTurn(ctx, turnRequest)
	if err != nil {
		writeError(writer, http.StatusInternalServerError, chatResponse{
			TurnID:    response.TurnID,
			Outcome:   &response.Outcome,
			SessionID: response.SessionID,
			RunID:     response.RunID,
			Error:     err.Error(),
		})
		return
	}
	writeJSON(writer, http.StatusOK, chatResponse{TurnID: response.TurnID, Outcome: &response.Outcome, SessionID: response.SessionID, RunID: response.RunID, Reply: response.Reply, ReplyKind: response.ReplyKind, ConversationType: response.ConversationType})
}

func (handler *handler) handleStopTurn(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
		return
	}
	values, err := readValues(writer, request)
	if err != nil {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
		return
	}
	turnID := strings.TrimSpace(values["turn_id"])
	if !validTurnID(turnID) {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: "valid turn_id is required"})
		return
	}
	service, releaseWorkspace, err := handler.serviceForWorkspace(request.Context(), values["workspace_id"])
	if err != nil {
		writeWorkspaceError(writer, err)
		return
	}
	defer releaseWorkspace()
	writeJSON(writer, http.StatusOK, map[string]bool{"stopped": service.StopTurn(turnID)})
}

type turnInputRequest struct {
	TurnID      string          `json:"turn_id"`
	WorkspaceID string          `json:"workspace_id"`
	Kind        string          `json:"kind"`
	Text        string          `json:"text"`
	Images      json.RawMessage `json:"images"`
	Files       json.RawMessage `json:"files"`
	Attachments json.RawMessage `json:"attachments"`
}

type turnInputResponse struct {
	Status string `json:"status"`
	ID     string `json:"id,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Text   string `json:"text,omitempty"`
	Error  string `json:"error,omitempty"`
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null" && trimmed != "[]" && trimmed != "{}"
}

// handleTurnInput queues steering or follow-up text for an active turn. Like
// stop, it is addressed by turn_id and never waits for the session lock.
func (handler *handler) handleTurnInput(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
		return
	}
	var body turnInputRequest
	request.Body = http.MaxBytesReader(writer, request.Body, maxRequestBodySize)
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		writeJSON(writer, http.StatusBadRequest, turnInputResponse{Status: "rejected", Error: err.Error()})
		return
	}
	reject := func(message string) {
		writeJSON(writer, http.StatusBadRequest, turnInputResponse{Status: "rejected", Error: message})
	}
	turnID := strings.TrimSpace(body.TurnID)
	if !validTurnID(turnID) {
		reject("valid turn_id is required")
		return
	}
	if hasJSONValue(body.Images) || hasJSONValue(body.Files) || hasJSONValue(body.Attachments) {
		reject("attachments are not supported for turn input")
		return
	}
	kind := turn.InputKind(strings.TrimSpace(body.Kind))
	if kind != turn.Steering && kind != turn.FollowUp {
		reject("kind must be steering or follow_up")
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		reject("text is required")
		return
	}
	service, releaseWorkspace, err := handler.serviceForWorkspace(request.Context(), body.WorkspaceID)
	if err != nil {
		writeWorkspaceError(writer, err)
		return
	}
	defer releaseWorkspace()
	input, err := service.AddTurnInput(turnID, kind, body.Text)
	switch {
	case err == nil:
		writeJSON(writer, http.StatusOK, turnInputResponse{Status: "accepted", ID: input.ID, Kind: string(input.Kind), Text: input.Text})
	case errors.Is(err, ErrTurnNotFound):
		writeJSON(writer, http.StatusNotFound, turnInputResponse{Status: "notfound", Error: "turn not found"})
	case errors.Is(err, turn.ErrInputClosed), errors.Is(err, session.ErrContextBusy):
		writeJSON(writer, http.StatusConflict, turnInputResponse{Status: "closed", Error: err.Error()})
	default:
		reject(err.Error())
	}
}

func (handler *handler) handleRun(writer http.ResponseWriter, request *http.Request) {
	service, releaseWorkspace, err := handler.serviceForWorkspace(request.Context(), request.URL.Query().Get("workspace_id"))
	if releaseWorkspace != nil {
		defer releaseWorkspace()
	}
	if err != nil {
		writeWorkspaceError(writer, err)
		return
	}
	if service.traceStore == nil {
		writeError(writer, http.StatusServiceUnavailable, chatResponse{Error: "trace store unavailable"})
		return
	}
	path := strings.TrimPrefix(request.URL.Path, "/api/v1/runs/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: "run id is required"})
		return
	}
	runID := parts[0]
	if request.Method == http.MethodGet && len(parts) == 1 {
		meta, err := service.traceStore.Load(runID)
		if err != nil {
			writeError(writer, http.StatusNotFound, chatResponse{Error: err.Error()})
			return
		}
		writeJSON(writer, http.StatusOK, meta)
		return
	}
	if request.Method == http.MethodPost && len(parts) == 2 && parts[1] == "feedback" {
		values, err := readValues(writer, request)
		if err != nil {
			writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
			return
		}
		feedback, err := service.traceStore.AddFeedback(runID, values["rating"], values["comment"], "http")
		if err != nil {
			writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
			return
		}
		writeJSON(writer, http.StatusOK, feedback)
		return
	}
	writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
}

func parseTurnRequest(values map[string]string) (TurnRequest, error) {
	message := strings.TrimSpace(values["message"])
	if message == "" {
		message = strings.TrimSpace(firstNonEmpty(values["desp"], values["text"]))
	}
	if message == "" {
		return TurnRequest{}, fmt.Errorf("message is required")
	}
	turnID := strings.TrimSpace(values["turn_id"])
	if turnID != "" && !validTurnID(turnID) {
		return TurnRequest{}, fmt.Errorf("invalid turn_id")
	}
	taskRelation := turn.Relation(strings.TrimSpace(values["task_relation"]))
	if !taskRelation.Valid() {
		return TurnRequest{}, fmt.Errorf("invalid task_relation")
	}
	var conversationType ConversationType
	if rawConversationType := strings.TrimSpace(values["conversation_type"]); rawConversationType != "" {
		parsedConversationType, parseErr := parseConversationType(rawConversationType)
		if parseErr != nil {
			return TurnRequest{}, parseErr
		}
		conversationType = parsedConversationType
	}
	return TurnRequest{
		SessionID:        strings.TrimSpace(firstNonEmpty(values["session_id"], values["session"])),
		Message:          message,
		TurnID:           turnID,
		TaskRelation:     taskRelation,
		ConversationType: conversationType,
		ReasoningEffort:  agent.DefaultReasoningEffort,
	}, nil
}

func readValues(writer http.ResponseWriter, request *http.Request) (map[string]string, error) {
	values := make(map[string]string)
	if request.Body == nil {
		return values, nil
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maxRequestBodySize)
	contentType := strings.ToLower(request.Header.Get("Content-Type"))
	if strings.Contains(contentType, "application/json") {
		var payload map[string]any
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			return nil, err
		}
		for key, value := range payload {
			switch typed := value.(type) {
			case string:
				values[key] = typed
			case nil:
				continue
			default:
				values[key] = fmt.Sprint(typed)
			}
		}
		return values, nil
	}

	if err := request.ParseForm(); err != nil {
		return nil, err
	}
	for key, entries := range request.Form {
		if len(entries) == 0 {
			continue
		}
		values[key] = entries[0]
	}
	return values, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func writeError(writer http.ResponseWriter, statusCode int, payload chatResponse) {
	writeJSON(writer, statusCode, payload)
}

func writeJSON(writer http.ResponseWriter, statusCode int, payload any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(statusCode)
	if err := json.NewEncoder(writer).Encode(payload); err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
	}
}

func writePlainText(writer http.ResponseWriter, statusCode int, body string) {
	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writer.WriteHeader(statusCode)
	_, _ = writer.Write([]byte(body))
}
