package server

import (
	"context"
	"errors"
	"log"
	"strings"

	"bqagent/internal/agent"
	"bqagent/internal/extagent"
)

// Native activity has its own ordered timeline, including partial answers on
// interruption. It is persisted in the same settlement as built-in results.
type externalReply struct {
	timeline   *externalTimeline
	tools      []agent.HistoryTool
	partial    string
	submission string
	result     extagent.TurnResponse
}

func (e *TurnExecutor) runExternal(ctx context.Context, input submission) (TurnResponse, error) {
	service, conversation, request, options := e.service, e.session.Conversation, e.request, e.options
	routedAgent, submission, resolvedFiles := input.agent, input.id, input.files
	var model, effort, serviceTier, interactionMode string
	if routedAgent == request.Agent {
		model = request.AgentModel
		effort = request.AgentEffort
		serviceTier = request.AgentServiceTier
		interactionMode = request.AgentInteractionMode
	}
	timeline := &externalTimeline{
		tokens:      options.TokenSink,
		sink:        options.ToolEventSink,
		textSink:    options.ExternalTextSink,
		planSink:    options.ExternalPlanSink,
		summarySink: options.ExternalSummarySink,
	}
	compact := extagent.ParseCompactCommand(input.prompt, len(request.Images)+len(request.Files) > 0)
	if compact != nil {
		compact.NativeOnly = request.queuedCompact
	}
	if compact != nil && options.ExternalCommandSink != nil {
		compact.Started = func() { options.ExternalCommandSink(routedAgent, "compact") }
	}
	steering := timeline.steering(service.activeTurns, request.TurnID, e.inputs, options.MessageSink, conversation, routedAgent)
	if steering != nil {
		steering.Target = options.InputTarget
	}
	var rewind *rewindAction
	if compact == nil && submission != "" && routedAgent == extagent.AgentCodex {
		if steering == nil {
			steering = &extagent.TurnSteering{}
		}
		point, pointErr := beginRewindPoint(conversation.Session, request.Message)
		if pointErr != nil {
			log.Printf("prepare %s rewind point: %v", routedAgent, pointErr)
		} else {
			prefix := conversation.Messages[:len(conversation.Messages)-1]
			steering.Started = func(state extagent.SessionState, nativeTurn string) {
				if err := point.save(conversation.Session, submission, state, nativeTurn, resolvedFiles, prefix); err != nil {
					log.Printf("save %s rewind point: %v", routedAgent, err)
				} else {
					rewind = &rewindAction{Agent: routedAgent, Target: submission, Epoch: conversation.Session.ContextNumber()}
				}
			}
		}
	}
	var report func(extagent.ContextUsage)
	if options.ExternalContextSink != nil {
		report = func(u extagent.ContextUsage) { options.ExternalContextSink(routedAgent, u) }
	}
	if err := ctx.Err(); err != nil {
		return TurnResponse{}, err
	}
	result, err := service.externalBroker.SendTurn(ctx, extagent.TurnRequest{
		ContextUsage:          report,
		ExpectedSession:       request.queuedBinding,
		Compact:               compact,
		Steering:              steering,
		Images:                request.Images,
		Activity:              timeline.observe,
		Model:                 model,
		Effort:                effort,
		ServiceTier:           serviceTier,
		InteractionMode:       interactionMode,
		InheritTierPreference: request.queuedTierInherited,
		BQSessionID:           conversation.Session.ID(),
		Agent:                 routedAgent,
		Prompt:                input.prompt + formatAttachmentContext(input.files),
		CWD:                   service.workspaceRoot,
		PermissionSink:        timeline.permissions(options.ACPPermissionSink),
	})
	historyTools, partial := timeline.finish()

	e.final.external = &externalReply{timeline: timeline, tools: historyTools, partial: partial, submission: submission, result: result}
	if err != nil {
		return TurnResponse{ReplyAgent: routedAgent}, err
	}
	if runRecorder := e.final.recorder; runRecorder != nil {
		_ = runRecorder.Event("external_agent", map[string]any{"agent": routedAgent, "transport": result.State.Transport, "external_session_id": result.State.ExternalSessionID})
	}
	return TurnResponse{

		Reply:                     result.Reply,
		ReplyAgent:                routedAgent,
		ReplyAgentCommand:         result.Command,
		ReplyAgentModel:           result.State.Model,
		ReplyAgentEffort:          result.State.Effort,
		ReplyAgentServiceTier:     result.State.ServiceTier,
		ReplyAgentInteractionMode: result.State.InteractionMode,
		ReplyAgentPreferredTier:   result.State.PreferredServiceTier,
		Rewind:                    rewind,
	}, nil
}

func (x *externalReply) record(response *TurnResponse, err error) error {
	if err != nil {
		notice := "执行失败：" + err.Error()
		if errors.Is(err, context.Canceled) {
			notice = "已停止生成。"
		}
		return x.timeline.recordReply(strings.TrimSpace(x.partial+"\n\n"+notice), x.tools, notice)
	}
	if err := x.timeline.recordReply(response.Reply, x.tools, ""); err != nil {
		return err
	}
	response.ReplyItemID = x.timeline.replyItemID
	return nil
}

func (x *externalReply) checkpoint(c *turnSession, r *TurnResponse) {
	if r.Rewind == nil && !(x.result.ForkTip && x.submission != "") {
		return
	}
	fork, err := saveReplyCheckpoint(c.Session, x.timeline.segment, x.submission, x.result, c.Messages)
	if err != nil {
		log.Printf("save %s fork point: %v", r.ReplyAgent, err)
		return
	}
	r.Fork = fork
}
