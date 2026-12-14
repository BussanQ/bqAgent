package server

import (
	"context"
	"errors"
	"strings"

	"bqagent/internal/extagent"
	"bqagent/internal/turn"
)

// TurnExecutor owns the three stages of a single request. Route handlers
// produce replies and history deltas. Only TurnFinalizer settles the turn.
type TurnExecutor struct {
	service *ConversationService
	request TurnRequest
	options TurnOptions
	message string
	inputs  *turn.InputQueue
	session *turnSession
	final   TurnFinalizer
}

func (e *TurnExecutor) Execute(ctx context.Context) (response TurnResponse, err error) {
	manager := SessionManager{service: e.service}
	defer manager.Close()
	e.session, err = manager.Open(ctx, e.request, e.options, e.message)
	if err != nil {
		return TurnResponse{}, err
	}
	e.final = TurnFinalizer{service: e.service, session: e.session, options: e.options, turnID: e.request.TurnID}
	control := isControlCommand(e.message)
	if control {
		e.final.control = e.message
	}
	defer e.final.close()
	defer func() {
		if failure := recover(); failure != nil {
			_ = e.final.Finish(ctx, &response, errors.New("turn aborted by panic"))
			panic(failure)
		}
		err = e.final.Finish(ctx, &response, err)
	}()
	if err = e.final.openLog(); err == nil {
		err = e.session.configure(ctx, e.options)
	}
	if err != nil {
		// An admitted turn may fail while restoring its snapshot. Capture the
		// failure without changing the last run that can receive feedback.
		e.final.startTrace(ctx, false)
		return TurnResponse{}, err
	}
	// Configuration and feedback must not replace the run targeted by /feedback.
	ctx = e.final.startTrace(ctx, !control)
	if err = ctx.Err(); err != nil {
		return TurnResponse{}, err
	}
	if control {
		return e.controlCommand()
	}
	return e.dispatch(ctx)
}

type submission struct {
	text   string
	files  []resolvedFileAttachment
	agent  extagent.AgentName
	prompt string
	id     string
}

func (e *TurnExecutor) submit(ctx context.Context) (submission, error) {
	service, conversation, request, message := e.service, e.session, e.request, e.message
	inputs, runRecorder := e.inputs, e.final.recorder
	modelMessage, skillInvocation, skillErr := service.rewriteSkillInvocation(message)
	if skillErr != nil {
		return submission{}, skillErr
	}
	if err := ctx.Err(); err != nil {
		return submission{}, err
	}
	resolvedFiles, attachmentErr := service.materializeFiles(conversation.Session.ID(), request.Files)
	if attachmentErr != nil {
		return submission{}, attachmentErr
	}
	modelMessage += formatAttachmentContext(resolvedFiles)
	// Slash commands (other than skill invocations) are handled without the
	// core agent loop, so nothing would ever consume queued input.
	if skillInvocation == nil && strings.HasPrefix(message, "/") {
		inputs.Close()
	}
	if skillInvocation != nil && runRecorder != nil {
		_ = runRecorder.Event("skill_invocation", map[string]any{
			"skill": skillInvocation.Skill.ID,
			"path":  skillInvocation.Skill.Path,
			"args":  skillInvocation.Args,
		})
	}

	input := submission{text: modelMessage, files: resolvedFiles}
	var routeErr error
	if conversation.kind != ConversationTypeGroup && conversation.mode == ChatModeRun && skillInvocation == nil {
		input.agent, input.prompt, _, routeErr = service.externalBroker.Resolve(message, conversation.Session.ID(), request.Agent, len(request.Images)+len(request.Files) > 0)
		if routeErr == nil {
			switch input.agent {
			case extagent.AgentCodex, extagent.AgentClaude, extagent.AgentOpenCode:
				input.id = turn.NewID()
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return submission{}, err
	}
	if err := conversation.AddSubmission(input.text, request.Images, input.id); err != nil {
		return submission{}, err
	}
	return input, routeErr
}

func (e *TurnExecutor) dispatch(ctx context.Context) (TurnResponse, error) {
	input, err := e.submit(ctx)
	if err != nil {
		return TurnResponse{}, err
	}
	if err = ctx.Err(); err != nil {
		return TurnResponse{}, err
	}
	if reply, handled, err := e.shortcut(ctx); handled || err != nil {
		return e.commandReply(reply, err)
	}
	if e.session.kind == ConversationTypeGroup {
		return e.runGroup(ctx, input.text)
	}
	id := e.session.Session.ID()
	switch input.agent {
	case builtinChatAgent:
		if err := e.service.externalBroker.UseBuiltin(id); err != nil {
			return TurnResponse{}, err
		}
	case extagent.AgentDefault:
		e.inputs.Close()
		return e.commandReply("switched to default model", e.service.externalBroker.Clear(id))
	case "":
	default:
		e.inputs.Close()
		return e.runExternal(ctx, input)
	}
	return e.runBuiltin(ctx, nil)
}
