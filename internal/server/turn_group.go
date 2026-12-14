package server

import (
	"context"
	"fmt"
)

func (e *TurnExecutor) runGroup(ctx context.Context, modelMessage string) (TurnResponse, error) {
	service, conversation, message := e.service, e.session, e.message
	inputs, options, groupConfig := e.inputs, e.options, conversation.group
	mentions, mentionErr := parseGroupMentions(message, groupConfig)
	if mentionErr != nil {
		return TurnResponse{}, mentionErr
	}
	coordinatorRequested := len(mentions) == 0 || hasGroupMention(mentions, groupScheduler)
	if !coordinatorRequested {
		// Direct participant replies never run the core agent loop.
		inputs.Close()
	}
	groupCoordinator := newGroupTurnCoordinator(service, conversation.Session.ID(), groupConfig, mentions, conversation.Messages, options.GroupEventSink, options.ACPPermissionSink)
	for index, participant := range mentions {
		if participant == groupScheduler {
			continue
		}
		consultResult, consultErr := groupCoordinator.consult(ctx, participant, modelMessage)
		callID := fmt.Sprintf("group-explicit-%d", index+1)
		if recordErr := recordSyntheticGroupConsult(&conversation.Messages, conversation.Session, callID, participant, consultResult); recordErr != nil {
			return TurnResponse{}, recordErr
		}
		if consultErr != nil && ctx.Err() != nil {
			return TurnResponse{}, ctx.Err()
		}
	}
	if !coordinatorRequested {
		reply := directGroupReply(groupCoordinator.replies)
		return TurnResponse{Reply: reply, ReplyKind: groupReplyKindParticipants}, nil
	}
	return e.runBuiltin(ctx, groupCoordinator)
}
