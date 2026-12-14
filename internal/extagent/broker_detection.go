package extagent

import (
	"context"
	"sync"
	"time"
)

// NewDetectingBroker returns immediately and probes external agents in the
// background. Detection-dependent operations wait for the probe, so callers do
// not observe a transient "unavailable" result merely because startup is still
// in progress.
func NewDetectingBroker(ctx context.Context, store *StateStore, config Config, factory ACPClientFactory, onDetected func(map[AgentName]DetectionResult)) *Broker {
	broker := NewLazyBroker(ctx, store, config, factory, onDetected)
	broker.startDetection()
	return broker
}

// NewLazyBroker defers probing installed programs until the first operation
// needing a transport. Loading a session binding alone never starts a process.
func NewLazyBroker(ctx context.Context, store *StateStore, config Config, factory ACPClientFactory, onDetected func(map[AgentName]DetectionResult)) *Broker {
	broker := newBroker(store, factory)
	if ctx == nil {
		ctx = context.Background()
	}
	broker.rootCtx = ctx
	probeCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	broker.detectionCancel = cancel
	broker.startDetection = sync.OnceFunc(func() {
		if probeCtx.Err() != nil {
			return
		}
		go func() {
			results := Detect(probeCtx, config, factory)
			if broker.publishDetections(results) && onDetected != nil {
				onDetected(results)
			}
		}()
	})
	return broker
}

func (broker *ExternalAgentBroker) publishDetections(detections map[AgentName]DetectionResult) bool {
	if broker == nil {
		return false
	}
	broker.mu.Lock()
	published := !broker.closed
	if published {
		broker.detections = cloneDetections(detections)
		broker.modelInventories = make(map[*AgentTransport]modelInventory)
		broker.detectedAt = time.Now().UTC()
	}
	broker.mu.Unlock()
	broker.detectionDone.Do(func() { close(broker.detectionReady) })
	return published
}

func cloneDetections(source map[AgentName]DetectionResult) map[AgentName]DetectionResult {
	cloned := make(map[AgentName]DetectionResult, len(source))
	for agent, result := range source {
		cloned[agent] = result
	}
	return cloned
}

func (broker *ExternalAgentBroker) waitForDetections(ctx context.Context) error {
	if broker == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	broker.startDetection()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-broker.detectionReady:
	}
	broker.mu.Lock()
	defer broker.mu.Unlock()
	if broker.closed {
		return errBrokerClosed
	}
	return nil
}

func (broker *ExternalAgentBroker) Detection(agent AgentName) DetectionResult {
	if broker == nil {
		return DetectionResult{Agent: agent}
	}
	broker.startDetection()
	<-broker.detectionReady
	broker.mu.Lock()
	defer broker.mu.Unlock()
	result, ok := broker.detections[agent]
	if !ok {
		result.Agent = agent
	}
	return result
}

func (broker *ExternalAgentBroker) AvailableAgents() []AgentName {
	if broker == nil {
		return nil
	}
	broker.startDetection()
	<-broker.detectionReady
	broker.mu.Lock()
	defer broker.mu.Unlock()
	available := make([]AgentName, 0)
	for _, agent := range SupportedAgents() {
		if broker.detections[agent].Preferred != nil {
			available = append(available, agent)
		}
	}
	return available
}
