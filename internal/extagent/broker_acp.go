package extagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

type acpClientKey struct {
	sessionID string
	agent     AgentName
}

// acpClientFuture represents exactly one in-progress factory/initialize cycle
// for a client key. Waiters share it but may independently abandon the wait via
// their context.
type acpClientFuture struct {
	done          chan struct{}
	generation    uint64
	client        ACPClient // set only while initialization is in progress
	clientClaimed bool      // Clear/Close or the initializer owns its final Close
	err           error
	abandoned     bool
}

func (broker *ExternalAgentBroker) sendACPAttempt(ctx context.Context, spec CommandSpec, state SessionState, req TurnRequest, opts PromptOptions, generation uint64, forceNewSession, allowReconnect bool) (TurnResponse, error) {
	cwd, prompt, permissionSink := req.CWD, req.Prompt, req.PermissionSink
	client, err := broker.sessionClient(ctx, state.BQSessionID, state.Agent, spec, cwd, generation, state.Transport)
	if err != nil {
		return TurnResponse{}, err
	}
	sessionID := state.ExternalSessionID
	if state.ForkBinding && (sessionID == "" || !client.LoadSessionSupported()) {
		return TurnResponse{}, errors.New("无法恢复分支的原生会话")
	}
	switch {
	case sessionID == "" || (forceNewSession && !client.LoadSessionSupported()):
		sessionID, err = client.NewSession(ctx, cwd)
	case client.LoadSessionSupported():
		sessionID, err = client.LoadSession(ctx, sessionID, cwd)
	default:
		// Keep using the active in-memory process for the session if load isn't supported.
	}
	if err != nil {
		if allowReconnect && ctx.Err() == nil && broker.generationCurrent(state.BQSessionID, generation) && isACPConnectionError(err) {
			broker.discardACPClient(state.BQSessionID, state.Agent, client)
			return broker.sendACPAttempt(ctx, spec, state, req, opts, generation, true, false)
		}
		return TurnResponse{}, err
	}
	if !broker.generationCurrent(state.BQSessionID, generation) {
		return TurnResponse{}, errBrokerSessionCleared
	}
	if state.ForkBinding && state.ExternalSessionID != sessionID {
		return TurnResponse{}, errors.New("Agent 恢复了其他会话，已取消发送")
	}
	if sink := contextUsageSink(ctx); sink != nil && state.ExternalSessionID != sessionID {
		sink(sessionID, ContextUsage{})
	}
	state.ExternalSessionID = sessionID
	if aware, ok := client.(interface {
		setContextPermissionHandler(func(context.Context, acpPermissionParams) acpPermissionOutcome)
	}); ok {
		aware.setContextPermissionHandler(func(permissionCtx context.Context, params acpPermissionParams) acpPermissionOutcome {
			return broker.awaitPermission(permissionCtx, state.BQSessionID, state.Agent, params, permissionSink, generation)
		})
		defer aware.setContextPermissionHandler(nil)
	} else if aware, ok := client.(acpPermissionAware); ok {
		aware.setPermissionHandler(func(params acpPermissionParams) acpPermissionOutcome {
			return broker.awaitPermission(ctx, state.BQSessionID, state.Agent, params, permissionSink, generation)
		})
		defer aware.setPermissionHandler(nil)
	}
	var reply string
	var began atomic.Bool
	promptCtx := ctx
	if state.Transport == TransportACP && allowReconnect {
		sink := ActivitySinkFromContext(ctx)
		promptCtx = context.WithValue(ctx, activityContextKey{}, ActivitySink(func(event Activity) {
			if event.ContextUsage == nil {
				began.Store(true)
			}
			if sink != nil {
				sink(event)
			}
		}))
	}
	configurable, supportsOptions := client.(interface {
		PromptWithOptions(context.Context, string, string, PromptOptions) (string, error)
	})
	var steering *TurnSteering
	if state.Transport == TransportAppServer && supportsOptions {
		steering = req.Steering
	}
	opts.Images, opts.Steering = req.Images, steering
	if observer, ok := permissionSink.(interface{ QuestionsSettled() }); ok && state.Transport == TransportAppServer && supportsOptions {
		opts.QuestionsSettled = observer.QuestionsSettled
	}
	hasMode := opts.InteractionMode != "" || opts.savedInteractionMode != ""
	if state.Model == "" && state.Effort == "" && opts.ServiceTier == "" && !hasMode && len(req.Images) == 0 && steering == nil && opts.QuestionsSettled == nil {
		reply, err = client.Prompt(promptCtx, sessionID, prompt)
	} else if supportsOptions {
		reply, err = configurable.PromptWithOptions(promptCtx, sessionID, prompt, opts)
	} else if modelClient, ok := client.(interface {
		PromptWithModel(context.Context, string, string, string) (string, error)
	}); ok && state.Effort == "" && opts.ServiceTier == "" && !hasMode && len(req.Images) == 0 {
		reply, err = modelClient.PromptWithModel(promptCtx, sessionID, prompt, state.Model)
	} else {
		return TurnResponse{}, fmt.Errorf("%s 适配器不支持当前请求的模型、强度或图片输入", state.Agent)
	}
	if err != nil {
		if state.Transport == TransportAppServer {
			// A started turn may already have changed files. Never replay it on a
			// new connection or fall back to CLI after a prompt failure.
			response := TurnResponse{State: state}
			if native, ok := client.(*codexAppServerClient); ok {
				// Resume readback is authoritative even if turn/start is refused.
				// Apply user overrides only after turn/start returns a turn ID.
				native.mu.Lock()
				applied, started := native.threadOptions, native.threadTurnStarted
				native.mu.Unlock()
				if applied.ExternalSessionID == sessionID && applied.InteractionMode != "" {
					response.State.InteractionMode = applied.InteractionMode
				}
				if started && applied.ExternalSessionID == sessionID && (hasMode || applied.PreferredServiceTier != "") {
					response.settingsAcknowledged = true
					if applied.PreferredServiceTier != "" {
						response.State.Model, response.State.Effort = applied.Model, applied.Effort
					}
					response.State.ServiceTier, response.State.PreferredServiceTier = applied.ServiceTier, applied.PreferredServiceTier
				}
			}
			broker.discardACPClient(state.BQSessionID, state.Agent, client)
			return response, err
		}
		if allowReconnect && ctx.Err() == nil && broker.generationCurrent(state.BQSessionID, generation) && isACPConnectionError(err) {
			broker.discardACPClient(state.BQSessionID, state.Agent, client)
			if began.Load() {
				// The agent may already have executed the tool. Reconnecting must
				// not implicitly run the user's prompt a second time.
				if client.LoadSessionSupported() {
					return TurnResponse{State: state}, err
				}
				return TurnResponse{}, err
			}
			return broker.sendACPAttempt(ctx, spec, state, req, opts, generation, true, false)
		}
		return TurnResponse{}, err
	}
	if !broker.generationCurrent(state.BQSessionID, generation) {
		return TurnResponse{}, errBrokerSessionCleared
	}
	state.ExternalSessionID = sessionID
	if client, ok := client.(*codexAppServerClient); ok {
		applied := client.threadSettings(sessionID)
		state.ServiceTier, state.PreferredServiceTier = applied.ServiceTier, applied.PreferredServiceTier
		state.InteractionMode = applied.InteractionMode
	}
	fork, ok := client.(interface{ SupportsConversationFork() bool })
	return TurnResponse{Reply: reply, State: state, ForkTip: state.Agent == AgentOpenCode && state.Transport == TransportACP && ok && fork.SupportsConversationFork()}, nil
}

func (broker *ExternalAgentBroker) discardACPClient(sessionID string, agent AgentName, expected ACPClient) {
	key := acpClientKey{sessionID: sessionID, agent: agent}
	broker.mu.Lock()
	client := broker.acpClients[key]
	if client == expected {
		delete(broker.acpClients, key)
	} else {
		client = nil
	}
	for requestID, pending := range broker.pendingPermissions {
		if pending.request.BQSessionID == sessionID && pending.request.Agent == agent {
			delete(broker.pendingPermissions, requestID)
			pending.cancel()
		}
	}
	broker.mu.Unlock()
	if client != nil {
		_ = client.Close()
	}
}

func isACPConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, os.ErrClosed) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "broken pipe") || strings.Contains(message, "closed pipe") || strings.Contains(message, "acp process exited")
}

func (broker *ExternalAgentBroker) acpClient(ctx context.Context, sessionID string, agent AgentName, spec CommandSpec, cwd string, generation uint64) (ACPClient, error) {
	return broker.sessionClient(ctx, sessionID, agent, spec, cwd, generation, TransportACP)
}

func (broker *ExternalAgentBroker) sessionClient(ctx context.Context, sessionID string, agent AgentName, spec CommandSpec, cwd string, generation uint64, transport TransportKind) (SessionClient, error) {
	key := acpClientKey{sessionID: sessionID, agent: agent}

	broker.mu.Lock()
	if broker.closed {
		broker.mu.Unlock()
		return nil, errBrokerClosed
	}
	if broker.sessionGenerations[sessionID] != generation {
		broker.mu.Unlock()
		return nil, errBrokerSessionCleared
	}
	if client := broker.acpClients[key]; client != nil {
		broker.mu.Unlock()
		return client, nil
	}
	if future := broker.acpInFlight[key]; future != nil {
		broker.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-future.done:
			if future.err != nil {
				return nil, future.err
			}
			return future.client, nil
		}
	}
	future := &acpClientFuture{done: make(chan struct{}), generation: generation}
	broker.acpInFlight[key] = future
	broker.mu.Unlock()

	var client ACPClient
	var err error
	if transport == TransportAppServer {
		client, err = NewCodexAppServerClient(broker.rootCtx, spec, cwd)
	} else {
		client, err = broker.acpFactory(broker.rootCtx, spec, cwd)
	}
	if err == nil {
		broker.mu.Lock()
		if broker.acpInFlight[key] == future && !future.abandoned {
			future.client = client
		}
		broker.mu.Unlock()
		initCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = client.Initialize(initCtx)
		cancel()
	}

	closeClient := broker.finishACPClient(key, future, client, err)
	if closeClient != nil {
		_ = closeClient.Close()
	}
	if future.err != nil {
		return nil, future.err
	}
	return client, nil
}

// finishACPClient publishes a successfully initialized client only when the
// same generation is still active. It returns a late client to close outside
// the broker lock.
func (broker *ExternalAgentBroker) finishACPClient(key acpClientKey, future *acpClientFuture, client ACPClient, initErr error) ACPClient {
	broker.mu.Lock()
	defer broker.mu.Unlock()

	active := !broker.closed && !future.abandoned && broker.sessionGenerations[key.sessionID] == future.generation && broker.acpInFlight[key] == future
	if active && initErr == nil {
		broker.acpClients[key] = client
		future.client = client
	} else if initErr == nil {
		if broker.closed {
			initErr = errBrokerClosed
		} else {
			initErr = errBrokerSessionCleared
		}
	}
	if broker.acpInFlight[key] == future {
		delete(broker.acpInFlight, key)
	}
	future.err = initErr
	close(future.done)
	if client != nil && (initErr != nil || !active) && !future.clientClaimed {
		future.client = nil
		future.clientClaimed = true
		return client
	}
	return nil
}
