package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"bqagent/internal/extagent"
	appruntime "bqagent/internal/runtime"
	"bqagent/internal/session"
)

type ConversationType string

const (
	ConversationTypeDefault          ConversationType = "default"
	ConversationTypeGroup            ConversationType = "group"
	builtinChatAgent                                  = "bqagent"
	groupScheduler                                    = builtinChatAgent
	groupConsultTool                                  = "consult_group_agent"
	groupReplyKindCoordinator                         = "coordinator"
	groupReplyKindParticipants                        = "participant_results"
	defaultGroupExternalAgentTimeout                  = 10 * time.Minute
)

type GroupParticipant struct {
	SupportsImages bool                   `json:"supports_images"`
	ID             string                 `json:"id"`
	Name           string                 `json:"name"`
	Kind           string                 `json:"kind"`
	Available      bool                   `json:"available"`
	Transport      extagent.TransportKind `json:"transport,omitempty"`
}

type GroupInfo struct {
	Scheduler    string             `json:"scheduler"`
	Participants []GroupParticipant `json:"participants"`
}

type GroupEvent struct {
	Kind        string `json:"kind"`
	CallID      string `json:"call_id"`
	Participant string `json:"participant"`
	Content     string `json:"content,omitempty"`
	Error       string `json:"error,omitempty"`
}

type GroupEventSink interface {
	EmitGroupEvent(GroupEvent)
}

func parseConversationType(value string) (ConversationType, error) {
	switch ConversationType(strings.ToLower(strings.TrimSpace(value))) {
	case "", ConversationTypeDefault:
		return ConversationTypeDefault, nil
	case ConversationTypeGroup:
		return ConversationTypeGroup, nil
	default:
		return "", fmt.Errorf("conversation_type must be default or group")
	}
}

func storedConversationType(value string) ConversationType {
	conversationType, err := parseConversationType(value)
	if err != nil {
		return ConversationTypeDefault
	}
	return conversationType
}

func persistedConversationType(value ConversationType) string {
	if value == ConversationTypeGroup {
		return string(value)
	}
	return ""
}

func (service *Service) GroupParticipants() []GroupParticipant {
	participants := []GroupParticipant{{ID: groupScheduler, Name: groupScheduler, Kind: "builtin", Available: true, SupportsImages: true}}
	if service == nil || service.externalBroker == nil {
		return participants
	}
	for _, name := range service.externalBroker.AvailableAgents() {
		detection := service.externalBroker.Detection(name)
		participant := GroupParticipant{ID: string(name), Name: string(name), Kind: "external", Available: detection.Preferred != nil}
		if detection.Preferred != nil {
			participant.Transport = detection.Preferred.Kind
			participant.SupportsImages = detection.Preferred.SupportsImages()
		}
		participants = append(participants, participant)
	}
	return participants
}

func newGroupConfig(participants []GroupParticipant) session.GroupConfig {
	ids := make([]string, 0, len(participants))
	for _, participant := range participants {
		if participant.Available {
			ids = append(ids, participant.ID)
		}
	}
	return session.GroupConfig{Version: session.GroupConfigVersion, Scheduler: groupScheduler, Participants: ids}
}

func groupInfo(config session.GroupConfig, service *Service) GroupInfo {
	available := map[string]GroupParticipant{}
	for _, participant := range service.GroupParticipants() {
		available[participant.ID] = participant
	}
	participants := make([]GroupParticipant, 0, len(config.Participants))
	for _, id := range config.Participants {
		participant, ok := available[id]
		if !ok {
			participant = GroupParticipant{ID: id, Name: id, Kind: "external", Available: false}
		}
		participants = append(participants, participant)
	}
	return GroupInfo{Scheduler: firstNonEmpty(strings.TrimSpace(config.Scheduler), groupScheduler), Participants: participants}
}

func (service *Service) GroupInfoForSession(sessionID string) (GroupInfo, error) {
	canonicalID, err := session.CanonicalID(sessionID)
	if err != nil {
		return GroupInfo{}, err
	}
	saved, err := service.store.Open(canonicalID)
	if err != nil {
		return GroupInfo{}, err
	}
	if storedConversationType(saved.Meta().ConversationType) != ConversationTypeGroup {
		return GroupInfo{}, fmt.Errorf("conversation is not a group")
	}
	config, err := saved.LoadGroupConfig()
	if err != nil {
		return GroupInfo{}, err
	}
	return groupInfo(config, service), nil
}

func (service *Service) AddGroupParticipant(sessionID, participantID string) (GroupInfo, error) {
	return service.addGroupParticipant(context.Background(), sessionID, participantID)
}

func (service *Service) addGroupParticipant(ctx context.Context, sessionID, participantID string) (GroupInfo, error) {
	participantID = strings.ToLower(strings.TrimSpace(participantID))
	if participantID == "" {
		return GroupInfo{}, fmt.Errorf("participant is required")
	}
	saved, release, err := appruntime.AcquireSession(ctx, service.store, sessionID, service.locker)
	if err == nil {
		defer release()
	}
	if err != nil {
		return GroupInfo{}, err
	}
	if storedConversationType(saved.Meta().ConversationType) != ConversationTypeGroup {
		return GroupInfo{}, fmt.Errorf("conversation is not a group")
	}
	config, err := saved.LoadGroupConfig()
	if err != nil {
		return GroupInfo{}, err
	}
	for _, existing := range config.Participants {
		if strings.EqualFold(existing, participantID) {
			return groupInfo(config, service), nil
		}
	}
	available := map[string]GroupParticipant{}
	for _, participant := range service.GroupParticipants() {
		if participant.Available {
			available[strings.ToLower(participant.ID)] = participant
		}
	}
	participant, ok := available[participantID]
	if !ok || participant.ID == groupScheduler {
		return GroupInfo{}, fmt.Errorf("群聊成员 @%s 不存在或不可用", participantID)
	}
	config.Participants = append(config.Participants, participant.ID)
	if err := saved.SaveGroupConfig(config); err != nil {
		return GroupInfo{}, err
	}
	return groupInfo(config, service), nil
}

func (service *Service) RemoveGroupParticipant(sessionID, participantID string) (GroupInfo, error) {
	return service.removeGroupParticipant(context.Background(), sessionID, participantID)
}

func (service *Service) removeGroupParticipant(ctx context.Context, sessionID, participantID string) (GroupInfo, error) {
	participantID = strings.ToLower(strings.TrimSpace(participantID))
	if participantID == "" {
		return GroupInfo{}, fmt.Errorf("participant is required")
	}
	if participantID == groupScheduler {
		return GroupInfo{}, fmt.Errorf("群聊调度员 @%s 不能删除", groupScheduler)
	}
	saved, release, err := appruntime.AcquireSession(ctx, service.store, sessionID, service.locker)
	if err == nil {
		defer release()
	}
	if err != nil {
		return GroupInfo{}, err
	}
	if storedConversationType(saved.Meta().ConversationType) != ConversationTypeGroup {
		return GroupInfo{}, fmt.Errorf("conversation is not a group")
	}
	config, err := saved.LoadGroupConfig()
	if err != nil {
		return GroupInfo{}, err
	}
	participants := make([]string, 0, len(config.Participants))
	removed := false
	for _, existing := range config.Participants {
		if strings.EqualFold(existing, participantID) {
			removed = true
			continue
		}
		participants = append(participants, existing)
	}
	if !removed {
		return groupInfo(config, service), nil
	}
	config.Participants = participants
	if err := saved.SaveGroupConfig(config); err != nil {
		return GroupInfo{}, err
	}
	return groupInfo(config, service), nil
}
