package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

type groupParticipantMutationRequest struct {
	WorkspaceID string `json:"workspace_id,omitempty"`
	SessionID   string `json:"session_id"`
	Participant string `json:"participant"`
}

func (handler *handler) handleGroupParticipants(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	if request.Method != http.MethodGet && request.Method != http.MethodPost && request.Method != http.MethodDelete {
		writeError(writer, http.StatusMethodNotAllowed, chatResponse{Error: "method not allowed"})
		return
	}
	if request.Method == http.MethodGet {
		service, releaseWorkspace, err := handler.serviceForWorkspace(request.Context(), request.URL.Query().Get("workspace_id"))
		if err != nil {
			writeWorkspaceError(writer, err)
			return
		}
		defer releaseWorkspace()
		writeJSON(writer, http.StatusOK, GroupInfo{Scheduler: groupScheduler, Participants: service.GroupParticipants()})
		return
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(request.Header.Get("Content-Type"), ";")[0]))
	if contentType != "application/json" {
		writeError(writer, http.StatusUnsupportedMediaType, chatResponse{Error: "content-type must be application/json"})
		return
	}
	request.Body = http.MaxBytesReader(writer, request.Body, 64<<10)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	var payload groupParticipantMutationRequest
	if err := decoder.Decode(&payload); err != nil {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: "invalid JSON request: " + err.Error()})
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: "request must contain exactly one JSON object"})
		return
	}
	service, releaseWorkspace, err := handler.serviceForWorkspace(request.Context(), payload.WorkspaceID)
	if err != nil {
		writeWorkspaceError(writer, err)
		return
	}
	defer releaseWorkspace()
	var info GroupInfo
	if request.Method == http.MethodDelete {
		info, err = service.removeGroupParticipant(request.Context(), payload.SessionID, payload.Participant)
	} else {
		info, err = service.addGroupParticipant(request.Context(), payload.SessionID, payload.Participant)
	}
	if err != nil {
		writeError(writer, http.StatusBadRequest, chatResponse{Error: err.Error()})
		return
	}
	writeJSON(writer, http.StatusOK, info)
}
