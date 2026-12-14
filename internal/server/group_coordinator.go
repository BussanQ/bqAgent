package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"

	"bqagent/internal/agent"
	"bqagent/internal/extagent"
	"bqagent/internal/session"
	"bqagent/internal/tools"
)

func promptForGroup(prompt agent.PromptSnapshot, config session.GroupConfig) agent.PromptSnapshot {
	participants := strings.Join(config.Participants, ", ")
	stable := strings.TrimSpace(prompt.Stable)
	if stable != "" {
		stable += "\n\n"
	}
	stable += `# Group conversation

You are bqagent, the coordinator of a shared-workspace group. Current members: ` + participants + `.

Without an @mention, infer the user's intent. Answer ordinary questions and greetings yourself. Delegate when the user asks for member participation or when independent work would materially improve the result. Respect requests to work alone or just summarize existing replies.

To involve a member, call consult_group_agent with that member's ID and a concrete task. Each call posts the member's own reply directly to the group. A written invitation does not contact anyone. If the user asks everyone to speak (e.g. "让大家介绍下自己"), call each allowed member individually for a fresh reply, then speak only for yourself. For requests naming members without @, consult just those requested. Never impersonate members, substitute earlier answers for requested new replies, or claim an unmade call. If someone cannot be reached, say so.

Explicit @mentions take priority. The server already calls explicitly tagged external members in order. When also tagged, use their results and only follow up with allowed members as needed. If tagged alone, you may consult any allowed member. Wait for replies, reconcile findings and give a concise conclusion without repeating the individual messages.`
	return agent.NewFrozenPromptSnapshot(stable, prompt.SessionContext)
}

var groupMentionPattern = regexp.MustCompile(`(?:^|[\s])@([A-Za-z][A-Za-z0-9_-]*)`)

func parseGroupMentions(message string, config session.GroupConfig) ([]string, error) {
	allowed := make(map[string]bool, len(config.Participants))
	for _, participant := range config.Participants {
		allowed[strings.ToLower(participant)] = true
	}
	seen := map[string]bool{}
	mentions := make([]string, 0)
	for _, match := range groupMentionPattern.FindAllStringSubmatch(message, -1) {
		id := strings.ToLower(match[1])
		if !allowed[id] {
			return nil, fmt.Errorf("群聊成员 @%s 不存在或不可用", match[1])
		}
		if !seen[id] {
			seen[id] = true
			mentions = append(mentions, id)
		}
	}
	return mentions, nil
}

type groupTurnCoordinator struct {
	service        *Service
	sessionID      string
	allowed        map[string]bool
	baseMessages   []map[string]any
	replies        []groupVisibleReply
	eventSink      GroupEventSink
	permissionSink extagent.ACPPermissionSink
	callSequence   atomic.Uint64
}

type groupVisibleReply struct {
	Participant string
	Content     string
	Failed      bool
}

func newGroupTurnCoordinator(service *Service, sessionID string, config session.GroupConfig, mentions []string, messages []map[string]any, sink GroupEventSink, permissionSink extagent.ACPPermissionSink) *groupTurnCoordinator {
	// Explicit external mentions narrow both direct dispatch and follow-up calls.
	candidates := mentions
	if len(mentions) == 0 || (len(mentions) == 1 && mentions[0] == groupScheduler) {
		candidates = config.Participants
	}
	allowed := map[string]bool{}
	for _, participant := range candidates {
		if participant != groupScheduler {
			allowed[participant] = true
		}
	}
	return &groupTurnCoordinator{service: service, sessionID: sessionID, allowed: allowed, baseMessages: messages, eventSink: sink, permissionSink: permissionSink}
}

func hasGroupMention(mentions []string, participant string) bool {
	for _, mention := range mentions {
		if mention == participant {
			return true
		}
	}
	return false
}

func (coordinator *groupTurnCoordinator) toolDefinition() (tools.Definition, bool) {
	participants := make([]string, 0, len(coordinator.allowed))
	for _, supported := range extagent.SupportedAgents() {
		if coordinator.allowed[string(supported)] {
			participants = append(participants, string(supported))
		}
	}
	if len(participants) == 0 {
		return tools.Definition{}, false
	}
	raw, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"participant": map[string]any{"type": "string", "enum": participants, "description": "Group participant to consult"},
			"task":        map[string]any{"type": "string", "description": "Concrete task or follow-up question for this participant"},
		},
		"required":             []string{"participant", "task"},
		"additionalProperties": false,
	})
	return tools.Definition{Type: "function", Function: tools.FunctionDefinition{
		Name: groupConsultTool, Description: "Assign a task to one group member and publish their own reply to the group. Call once per requested member, even without @mentions.", RawParameters: raw,
	}}, true
}

func (coordinator *groupTurnCoordinator) function() tools.Function {
	return func(ctx context.Context, args map[string]any) (string, error) {
		participant, _ := args["participant"].(string)
		task, _ := args["task"].(string)
		return coordinator.consult(ctx, participant, task)
	}
}

func (coordinator *groupTurnCoordinator) consult(ctx context.Context, participant, task string) (string, error) {
	participant = strings.ToLower(strings.TrimSpace(participant))
	task = strings.TrimSpace(task)
	if !coordinator.allowed[participant] {
		return "", fmt.Errorf("participant @%s is not allowed for this turn", participant)
	}
	if task == "" {
		return "", fmt.Errorf("task is required")
	}
	callID := fmt.Sprintf("group-%d", coordinator.callSequence.Add(1))
	coordinator.emit(GroupEvent{Kind: "participant_start", CallID: callID, Participant: participant})
	timeout := coordinator.service.groupExternalAgentTimeout
	agentCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := coordinator.service.externalBroker.SendGroupTurn(agentCtx, extagent.TurnRequest{
		BQSessionID:    coordinator.sessionID,
		Agent:          extagent.AgentName(participant),
		Prompt:         coordinator.participantPrompt(participant, task),
		CWD:            coordinator.service.workspaceRoot,
		PermissionSink: coordinator.permissionSink,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			_ = coordinator.service.externalBroker.ClearGroup(coordinator.sessionID)
			err = fmt.Errorf("群聊外部 Agent @%s 执行超时（%s）", participant, timeout)
		}
		coordinator.replies = append(coordinator.replies, groupVisibleReply{Participant: participant, Content: err.Error(), Failed: true})
		coordinator.emit(GroupEvent{Kind: "participant_error", CallID: callID, Participant: participant, Error: err.Error()})
		return fmt.Sprintf("Group participant @%s failed: %v", participant, err), err
	}
	reply := strings.TrimSpace(result.Reply)
	coordinator.replies = append(coordinator.replies, groupVisibleReply{Participant: participant, Content: reply})
	coordinator.emit(GroupEvent{Kind: "participant_message", CallID: callID, Participant: participant, Content: reply})
	return fmt.Sprintf("Group participant @%s replied:\n%s", participant, reply), nil
}

func (coordinator *groupTurnCoordinator) participantPrompt(participant, task string) string {
	contextText := sharedGroupContext(coordinator.baseMessages, coordinator.replies)
	return fmt.Sprintf(`You are @%s, a member of a bqagent-coordinated group conversation. Your reply is posted directly to the group under your name. Speak for yourself and address the user directly. Work in the shared workspace when the task requires it. The following bounded transcript is the authoritative current group context and may overlap with context from your external session. Read other members' conclusions before responding. Return a concise, self-contained reply and do not try to dispatch another agent.

<shared_group_context>
%s
</shared_group_context>

<assigned_task>
%s
</assigned_task>`, participant, contextText, task)
}

func (coordinator *groupTurnCoordinator) emit(event GroupEvent) {
	if coordinator.eventSink != nil {
		coordinator.eventSink.EmitGroupEvent(event)
	}
}

func directGroupReply(replies []groupVisibleReply) string {
	parts := make([]string, 0, len(replies))
	for _, reply := range replies {
		heading := "@" + reply.Participant
		if reply.Failed {
			heading += " 执行失败"
		}
		parts = append(parts, heading+":\n"+strings.TrimSpace(reply.Content))
	}
	return strings.Join(parts, "\n\n")
}

func isExternalRouteCommand(message string) bool {
	return extagent.IsRouteCommand(message)
}
