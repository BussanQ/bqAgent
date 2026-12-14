package server

import (
	"sync/atomic"
	"time"

	"bqagent/internal/agent"
)

// defaultChannelTurnTimeout bounds one full channel turn (all agent loop
// iterations and tool calls); each LLM HTTP request is separately bounded by
// the client's own timeout.
const defaultChannelTurnTimeout = 10 * time.Minute

const (
	defaultChannelStageTimeout       = 90 * time.Second
	defaultChannelStageMaxIterations = 20
)

// Message-channel entry points use a conservative budget because their delivery
// constraints differ from WebUI. CHANNEL_AGENT_MAX_ITERATIONS can still override
// it explicitly; WebUI uses the service's global runaway valve instead.
const DefaultChannelMaxIterations = 30

var channelTurnTimeoutNanos atomic.Int64
var channelMaxIterations atomic.Int64
var channelStageTimeoutNanos atomic.Int64
var channelStageMaxIterations atomic.Int64

func ChannelTurnTimeout() time.Duration {
	if nanos := channelTurnTimeoutNanos.Load(); nanos > 0 {
		return time.Duration(nanos)
	}
	return defaultChannelTurnTimeout
}

func SetChannelTurnTimeout(timeout time.Duration) {
	if timeout <= 0 {
		channelTurnTimeoutNanos.Store(0)
		return
	}
	channelTurnTimeoutNanos.Store(int64(timeout))
}

func ChannelMaxIterations() int {
	if value := channelMaxIterations.Load(); value > 0 {
		return int(value)
	}
	return DefaultChannelMaxIterations
}

func SetChannelMaxIterations(maxIterations int) {
	if maxIterations <= 0 {
		channelMaxIterations.Store(0)
		return
	}
	channelMaxIterations.Store(int64(maxIterations))
}

func ChannelStageTimeout() time.Duration {
	if value := channelStageTimeoutNanos.Load(); value > 0 {
		return time.Duration(value)
	}
	return defaultChannelStageTimeout
}

func SetChannelStageTimeout(timeout time.Duration) {
	if timeout <= 0 {
		channelStageTimeoutNanos.Store(0)
		return
	}
	channelStageTimeoutNanos.Store(int64(timeout))
}

func ChannelStageMaxIterations() int {
	if value := channelStageMaxIterations.Load(); value > 0 {
		return int(value)
	}
	return defaultChannelStageMaxIterations
}

func SetChannelStageMaxIterations(maxIterations int) {
	if maxIterations <= 0 {
		channelStageMaxIterations.Store(0)
		return
	}
	channelStageMaxIterations.Store(int64(maxIterations))
}

func InteractiveChannelStageConfig() agent.StageConfig {
	return agent.StageConfig{
		MaxIterations:  ChannelStageMaxIterations(),
		Timeout:        ChannelStageTimeout(),
		LoopProtection: true,
	}
}
