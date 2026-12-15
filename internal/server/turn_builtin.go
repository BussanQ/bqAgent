package server

import (
	"context"

	"bqagent/internal/agent"
	"bqagent/internal/extagent"
	appruntime "bqagent/internal/runtime"
	"bqagent/internal/tools"
)

func (e *TurnExecutor) runBuiltin(ctx context.Context, groupCoordinator *groupTurnCoordinator) (TurnResponse, error) {
	if err := ctx.Err(); err != nil {
		return TurnResponse{}, err
	}
	service, conversation, request, options := e.service, e.session, e.request, e.options
	mode, conversationType, effectiveModel := conversation.mode, conversation.kind, conversation.model
	progressWriter := options.ProgressWriter
	if progressWriter == nil {
		progressWriter = options.OutputWriter
	}
	if options.InputTarget != nil && mode == ChatModeRun && conversationType != ConversationTypeGroup {
		options.InputTarget(extagent.SessionState{Agent: builtinChatAgent, Model: effectiveModel, Effort: string(request.ReasoningEffort)})
	}
	functions := service.functionsForTurn(request.PeerKey, conversation.Session.ID())
	definitions := append([]tools.Definition(nil), service.toolDefinitions...)
	mcpDefinitions, mcpFunctions := service.mcp.Snapshot()
	definitions = append(definitions, mcpDefinitions...)
	for name, function := range mcpFunctions {
		functions[name] = function
	}
	if groupCoordinator != nil {
		if definition, ok := groupCoordinator.toolDefinition(); ok {
			definitions = append(definitions, definition)
			functions[groupConsultTool] = groupCoordinator.function()
		}
	}
	sink := options.MessageSink
	if sink != nil {
		sink = e.final.observe
	}
	runner := appruntime.AgentRunner{Client: service.client, Model: effectiveModel, TaskToolEnabled: service.taskToolEnabled, Options: agent.Options{
		EnableNativeWebSearch:   options.Invocation != Evaluation,
		ReadOnly:                mode == ChatModeAsk,
		APIType:                 service.apiType,
		LogWriter:               e.final.logWriter,
		ToolDefinitions:         definitions,
		Functions:               functions,
		Stream:                  options.Stream,
		WorkspaceRoot:           service.workspaceRoot,
		ProgressWriter:          progressWriter,
		TokenSink:               options.TokenSink,
		TurnID:                  request.TurnID,
		MessageSink:             sink,
		TaskRelation:            request.TaskRelation,
		ToolEventSink:           options.ToolEventSink,
		Context:                 service.context,
		BashJobs:                service.bashJobOptions,
		InvestigationRoundLimit: service.investigationRoundLimit,
		DeliveryReviewEnabled:   service.deliveryReviewEnabled,
		Stage:                   options.Stage,
		ReasoningEffort:         request.ReasoningEffort,
		Trace:                   e.final.recorder,
	}}

	maxTurns := service.maxTurns
	if options.MaxIterations > 0 {
		maxTurns = options.MaxIterations
	}
	turnResult, err := runner.Execute(ctx, conversation.Conversation, maxTurns)

	e.final.managed = &turnResult
	if err != nil {
		return TurnResponse{}, err
	}
	response := TurnResponse{
		Reply:      turnResult.Reply,
		Generation: generationMetricsFromAgent(turnResult.Generation),
		Streamed:   options.Stream,
	}
	if conversationType == ConversationTypeGroup {
		response.ReplyKind = groupReplyKindCoordinator
	}
	return response, nil
}
