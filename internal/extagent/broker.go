package extagent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	errBrokerClosed         = errors.New("external agent broker is closed")
	errBrokerSessionCleared = errors.New("external agent session was cleared")
	ErrPermissionNotFound   = errors.New("ACP permission request was not found or is no longer active")
)

// Broker is the short name used by existing transport adapters.
type Broker = ExternalAgentBroker

// ExternalAgentBroker owns native sessions, transport selection and active prompts.
type ExternalAgentBroker struct {
	store      *StateStore
	detections map[AgentName]DetectionResult
	acpFactory ACPClientFactory
	cli        CLIAdapter
	// rootCtx bounds the lifetime of spawned external-agent subprocesses. It
	// is the broker's lifecycle context, never a single turn's context, so a
	// shared client survives between turns and dies on shutdown or Close.
	rootCtx         context.Context
	detectionReady  chan struct{}
	startDetection  func()
	detectedAt      time.Time
	detectionDone   sync.Once
	detectionCancel context.CancelFunc

	mu                 sync.Mutex
	acpClients         map[acpClientKey]ACPClient
	modelInventories   map[*AgentTransport]modelInventory
	acpInFlight        map[acpClientKey]*acpClientFuture
	sessionGenerations map[string]uint64
	sessionLocks       map[string]*sync.Mutex
	pendingPermissions map[string]*pendingPermission
	closed             bool
}

func NewBroker(store *StateStore, detections map[AgentName]DetectionResult, factory ACPClientFactory) *Broker {
	broker := newBroker(store, factory)
	broker.publishDetections(detections)
	return broker
}

func newBroker(store *StateStore, factory ACPClientFactory) *Broker {
	if factory == nil {
		factory = NewACPClient
	}
	return &Broker{
		store:              store,
		detections:         map[AgentName]DetectionResult{},
		acpFactory:         factory,
		rootCtx:            context.Background(),
		detectionReady:     make(chan struct{}),
		startDetection:     func() {},
		acpClients:         map[acpClientKey]ACPClient{},
		acpInFlight:        map[acpClientKey]*acpClientFuture{},
		sessionGenerations: map[string]uint64{},
		sessionLocks:       map[string]*sync.Mutex{},
		pendingPermissions: map[string]*pendingPermission{},
	}
}

func (broker *ExternalAgentBroker) Resolve(message, sessionID string, selected AgentName, attachments bool) (AgentName, string, bool, error) {
	agent, prompt, explicit, err := ParseRouteWithAttachments(message, attachments)
	if err != nil {
		return "", "", false, err
	}
	if explicit {
		return agent, prompt, true, nil
	}
	if selected != "" {
		return selected, prompt, false, nil
	}
	active, err := broker.ActiveAgent(sessionID)
	return active, prompt, false, err
}

func (broker *ExternalAgentBroker) ActiveAgent(sessionID string) (AgentName, error) {
	state, err := broker.ActiveSession(sessionID)
	return state.Agent, err
}

func (broker *ExternalAgentBroker) ActiveSession(sessionID string) (SessionState, error) {
	if broker == nil || broker.store == nil || sessionID == "" {
		return SessionState{}, nil
	}
	return broker.store.Load(sessionID)
}

// UseBuiltin deselects the external agent without deleting its resume ID.
// Explicit /default and session deletion still clear all external state.
func (broker *ExternalAgentBroker) UseBuiltin(sessionID string) error {
	if broker == nil || broker.store == nil {
		return nil
	}
	lock := broker.sessionLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	active, err := broker.ActiveAgent(sessionID)
	if err != nil || active == "" {
		return err
	}
	return broker.store.Save(SessionState{BQSessionID: sessionID})
}

func (broker *ExternalAgentBroker) Clear(sessionID string) error {
	return broker.clear(sessionID, false)
}

func (broker *ExternalAgentBroker) ClearGroup(sessionID string) error {
	return broker.clear(sessionID, true)
}

func (broker *ExternalAgentBroker) clear(sessionID string, group bool) error {
	if broker == nil || broker.store == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("session_id is required")
	}

	// Serialize invalidation and deletion with the complete turn transaction so
	// a SendTurn that started earlier cannot save its state after Clear returns.
	sessionLock := broker.sessionLock(sessionID)
	sessionLock.Lock()
	defer sessionLock.Unlock()

	// Invalidate cached and initializing clients while holding the map lock, but
	// never wait for a process there. An initializer that finishes after Clear
	// observes its abandoned generation and closes its own late client instead of
	// putting it back in the cache.
	clients := broker.invalidateSession(sessionID)
	var firstErr error
	for _, client := range clients {
		if err := client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	var storeErr error
	if group {
		storeErr = broker.store.ClearGroup(sessionID)
	} else {
		storeErr = broker.store.Clear(sessionID)
	}
	if storeErr != nil && firstErr == nil {
		firstErr = storeErr
	}
	return firstErr
}

// sessionLock serializes stateful work for one BQ session while allowing
// unrelated sessions to proceed independently. ACP process initialization still
// releases broker.mu in acpClient.
func (broker *ExternalAgentBroker) sessionLock(sessionID string) *sync.Mutex {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	lock := broker.sessionLocks[sessionID]
	if lock == nil {
		lock = &sync.Mutex{}
		broker.sessionLocks[sessionID] = lock
	}
	return lock
}

func (broker *ExternalAgentBroker) invalidateSession(sessionID string) []ACPClient {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	broker.sessionGenerations[sessionID]++
	clients := make([]ACPClient, 0)
	for key, client := range broker.acpClients {
		if key.sessionID != sessionID {
			continue
		}
		clients = append(clients, client)
		delete(broker.acpClients, key)
	}
	for key, future := range broker.acpInFlight {
		if key.sessionID != sessionID {
			continue
		}
		future.abandoned = true
		if future.client != nil {
			clients = append(clients, future.client)
			future.client = nil
			future.clientClaimed = true
		}
		delete(broker.acpInFlight, key)
	}
	for requestID, pending := range broker.pendingPermissions {
		if pending.request.BQSessionID != sessionID {
			continue
		}
		delete(broker.pendingPermissions, requestID)
		pending.cancel()
	}
	return clients
}

func (broker *ExternalAgentBroker) sessionGeneration(sessionID string) (uint64, error) {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	if broker.closed {
		return 0, errBrokerClosed
	}
	return broker.sessionGenerations[sessionID], nil
}

func (broker *ExternalAgentBroker) generationCurrent(sessionID string, generation uint64) bool {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	return !broker.closed && broker.sessionGenerations[sessionID] == generation
}

// acpClient coalesces startup by key. Both ACPClientFactory and Initialize can
// spawn processes or block, so they deliberately run outside broker.mu.
func (broker *ExternalAgentBroker) Close() error {
	if broker == nil {
		return nil
	}

	// Detach all clients first. Closing processes may wait for them to exit and
	// must not hold the map lock while a future or waiter needs to make progress.
	broker.mu.Lock()
	broker.closed = true
	detectionCancel := broker.detectionCancel
	clients := make([]ACPClient, 0, len(broker.acpClients)+len(broker.acpInFlight))
	for key, client := range broker.acpClients {
		clients = append(clients, client)
		delete(broker.acpClients, key)
	}
	for key, future := range broker.acpInFlight {
		future.abandoned = true
		if future.client != nil {
			clients = append(clients, future.client)
			future.client = nil
			future.clientClaimed = true
		}
		delete(broker.acpInFlight, key)
	}
	for requestID, pending := range broker.pendingPermissions {
		delete(broker.pendingPermissions, requestID)
		pending.cancel()
	}
	broker.mu.Unlock()
	if detectionCancel != nil {
		detectionCancel()
	}
	broker.detectionDone.Do(func() { close(broker.detectionReady) })

	var firstErr error
	for _, client := range clients {
		if err := client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
