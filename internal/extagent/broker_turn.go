package extagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

func (broker *ExternalAgentBroker) SendTurn(ctx context.Context, request TurnRequest) (TurnResponse, error) {
	return broker.sendTurn(ctx, request, false)
}

func (broker *ExternalAgentBroker) SendGroupTurn(ctx context.Context, request TurnRequest) (TurnResponse, error) {
	return broker.sendTurn(ctx, request, true)
}

func (broker *ExternalAgentBroker) sendTurn(ctx context.Context, request TurnRequest, group bool) (TurnResponse, error) {
	if request.Activity != nil {
		ctx = context.WithValue(ctx, activityContextKey{}, request.Activity)
	}
	if broker == nil || broker.store == nil {
		return TurnResponse{}, fmt.Errorf("external agent broker is not configured")
	}
	request.BQSessionID = strings.TrimSpace(request.BQSessionID)
	if request.BQSessionID == "" {
		return TurnResponse{}, fmt.Errorf("session_id is required")
	}
	if err := broker.waitForDetections(ctx); err != nil {
		return TurnResponse{}, err
	}
	// Direct broker callers and the WebUI share the context boundary lock.
	scoped := false
	var contextDir string
	var contextEpoch int
	if !group && broker.store.sessions != nil {
		s, openErr := broker.store.sessions.Open(request.BQSessionID)
		if openErr != nil && !os.IsNotExist(openErr) {
			return TurnResponse{}, openErr
		}
		if openErr == nil {
			gate, err := s.OpenContextLock(false)
			if err != nil {
				return TurnResponse{}, err
			}
			defer gate.Close()
			if err := s.RefreshContexts(); err != nil {
				return TurnResponse{}, err
			}
			scoped = s.ContextNumber() > 0
			contextDir = s.ContextDir()
			contextEpoch = s.ContextNumber()
		}
	}
	// Load, external work, generation validation, and Save comprise one session
	// transaction. This prevents concurrent turns from losing a newly issued
	// external session ID and makes Clear a durable fencing operation.
	sessionLock := broker.sessionLock(request.BQSessionID)
	sessionLock.Lock()
	defer sessionLock.Unlock()

	generation, err := broker.sessionGeneration(request.BQSessionID)
	if err != nil {
		return TurnResponse{}, err
	}
	broker.mu.Lock()
	detection := broker.detections[request.Agent]
	broker.mu.Unlock()
	if detection.Preferred == nil {
		return TurnResponse{}, fmt.Errorf("agent %q is unavailable", request.Agent)
	}

	var state SessionState
	if group {
		state, err = broker.store.LoadGroup(request.BQSessionID, request.Agent)
	} else {
		state, err = broker.store.stateForAgent(request.BQSessionID, request.Agent)
	}
	if err != nil {
		return TurnResponse{}, err
	}
	if state.Agent != "" && state.Agent != request.Agent {
		state = SessionState{BQSessionID: request.BQSessionID}
	}
	state.BQSessionID = request.BQSessionID
	state.Agent = request.Agent
	transport, err := transportForSession(detection, state)
	if err != nil {
		return TurnResponse{}, err
	}
	state.Transport = transport.Kind
	if !supportsInteractionMode(state.Agent, transport.Kind) {
		state.InteractionMode = ""
	}
	if state.Transport != TransportAppServer {
		state.ServiceTier, state.PreferredServiceTier = "", ""
	}
	if request.ExpectedSession != "" && request.ExpectedSession != state.ExternalSessionID {
		return TurnResponse{}, fmt.Errorf("%s 的原生会话已经更换，排队命令未执行", state.Agent)
	}
	if request.Compact != nil && request.Compact.NativeOnly && (group || !compactSupported(transport)) {
		return TurnResponse{}, fmt.Errorf("%s 的当前会话无法执行排队的 /compact", state.Agent)
	}
	if len(request.Images) > 0 && !transport.SupportsImages() {
		return TurnResponse{}, fmt.Errorf("%s 当前使用的 %s 接口不支持图片", request.Agent, transport.Kind)
	}
	previousSettings := state
	if !group && request.ContextUsage != nil {
		var finish func()
		ctx, finish = trackContextUsage(ctx, contextDir, contextEpoch, state, firstNonEmpty(request.Model, state.Model), request.ContextUsage)
		defer finish()
	}
	var response TurnResponse
	if !group && request.Compact != nil && transport.Kind != TransportACP && (state.Agent == AgentPi || state.Agent == AgentCodex || state.Agent == AgentClaude) {
		response, err = broker.compact(ctx, transport, state, request, generation)
	} else {
		// Only the single-chat transports above own this host command. Other
		// adapters receive their advertised slash command as an ordinary prompt.
		request.Compact = nil
		options, optionErr := broker.optionsForTurn(ctx, request, state, transport.Kind)
		if optionErr != nil {
			return TurnResponse{}, optionErr
		}
		state.Model, state.Effort = options.Model, options.Effort

		switch transport.Kind {
		case TransportACP, TransportAppServer:
			response, err = broker.sendACPAttempt(ctx, transport.Command, state, request, options, generation, false, true)
		case TransportCLI:
			ask := func(dialogCtx context.Context, params acpPermissionParams) acpPermissionOutcome {
				return broker.awaitPermission(dialogCtx, state.BQSessionID, state.Agent, params, request.PermissionSink, generation)
			}
			if group && state.Agent == AgentClaude {
				ask = nil
			}
			spec := transport.Command
			if scoped {
				spec.Args = scopedCLIArgs(state.Agent, spec.Args)
			}
			response, err = broker.cli.sendTurn(ctx, spec, state, request, ask)
		default:
			err = fmt.Errorf("unsupported transport %q", detection.Preferred.Kind)
		}
	}
	if err != nil {
		if response.Command == "" && response.State.ExternalSessionID != "" && broker.generationCurrent(request.BQSessionID, generation) {
			// Keep a newly created thread resumable even when its first turn fails.
			if !response.settingsAcknowledged {
				response.State.Model = previousSettings.Model
				response.State.Effort = previousSettings.Effort
				response.State.ServiceTier = previousSettings.ServiceTier
				response.State.PreferredServiceTier = previousSettings.PreferredServiceTier
			}
			var saveErr error
			if group {
				saveErr = broker.store.SaveGroup(response.State)
			} else {
				saveErr = broker.store.Save(response.State)
			}
			if saveErr != nil {
				return TurnResponse{}, errors.Join(err, saveErr)
			}
		}
		return TurnResponse{}, err
	}
	if !broker.generationCurrent(request.BQSessionID, generation) {
		return TurnResponse{}, errBrokerSessionCleared
	}
	var saveErr error
	if group {
		saveErr = broker.store.SaveGroup(response.State)
	} else {
		saveErr = broker.store.Save(response.State)
	}
	if saveErr != nil {
		return TurnResponse{}, saveErr
	}
	return response, nil
}
