package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"bqagent/internal/agent"
)

var ErrChannelTurnInProgress = errors.New("channel turn already in progress")

const (
	channelTurnInProgressReply = "上一条消息仍在处理中，请稍后再试。"
	channelTurnTimedOutReply   = "处理超时，请稍后重试。"
	channelTurnFailedReply     = "处理出错，请稍后重试。"
)

type ChannelConversationState struct {
	SessionID        string
	LastCompletedKey string
	PendingKey       string
	PendingReply     string
	LastError        string
}

type ChannelTurnOptions struct {
	PeerKey      string
	DedupeKey    string
	Message      string
	Images       []agent.ImageAttachment
	LoadState    func() (ChannelConversationState, error)
	SaveState    func(ChannelConversationState) error
	SendReply    func(context.Context, string) error
	SendProgress func(context.Context, string) error
	SendFailure  func(context.Context, string) error
	Stage        agent.StageConfig
}

func (options ChannelTurnOptions) progressSender() func(context.Context, string) error {
	if options.SendProgress != nil {
		return options.SendProgress
	}
	return options.SendReply
}

func (options ChannelTurnOptions) failureSender() func(context.Context, string) error {
	if options.SendFailure != nil {
		return options.SendFailure
	}
	return options.SendProgress
}

type ChannelTurnRunner struct {
	service *Service
	locker  *KeyedLocker
}

func NewChannelTurnRunner(service *Service) *ChannelTurnRunner {
	return &ChannelTurnRunner{service: service, locker: NewKeyedLocker()}
}

type channelProgressWriter struct {
	ctx          context.Context
	sendProgress func(context.Context, string) error
	mu           sync.Mutex
}

func newChannelProgressWriter(ctx context.Context, sendProgress func(context.Context, string) error) *channelProgressWriter {
	if sendProgress == nil {
		return nil
	}
	return &channelProgressWriter{ctx: ctx, sendProgress: sendProgress}
}

func (writer *channelProgressWriter) Write(data []byte) (int, error) {
	if writer == nil || writer.sendProgress == nil {
		return len(data), nil
	}
	message := strings.TrimSpace(string(data))
	if message == "" {
		return len(data), nil
	}
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if err := writer.sendProgress(writer.ctx, message); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (runner *ChannelTurnRunner) Process(ctx context.Context, options ChannelTurnOptions) (ChannelConversationState, error) {
	return runner.process(ctx, options, true)
}

func (runner *ChannelTurnRunner) TryProcess(ctx context.Context, options ChannelTurnOptions) (ChannelConversationState, error) {
	return runner.process(ctx, options, false)
}

func (runner *ChannelTurnRunner) processStopCommand(ctx context.Context, options ChannelTurnOptions, peerKey string, dedupeKey string) (ChannelConversationState, error) {
	state, err := options.LoadState()
	if err != nil {
		return ChannelConversationState{}, err
	}
	if dedupeKey != "" && dedupeKey == state.LastCompletedKey {
		return state, nil
	}
	response, err := runner.service.HandleTurn(ctx, TurnRequest{SessionID: state.SessionID, PeerKey: peerKey, Message: options.Message})
	if err != nil {
		return state, err
	}
	if err := options.SendReply(ctx, response.Reply); err != nil {
		state.LastError = err.Error()
		_ = options.SaveState(state)
		return state, err
	}
	if dedupeKey != "" {
		state.LastCompletedKey = dedupeKey
	}
	state.PendingKey = ""
	state.PendingReply = ""
	state.LastError = ""
	return state, options.SaveState(state)
}

func (runner *ChannelTurnRunner) process(ctx context.Context, options ChannelTurnOptions, waitForLock bool) (ChannelConversationState, error) {
	if runner == nil || runner.service == nil {
		return ChannelConversationState{}, fmt.Errorf("service is required")
	}
	if options.LoadState == nil {
		return ChannelConversationState{}, fmt.Errorf("load state is required")
	}
	if options.SaveState == nil {
		return ChannelConversationState{}, fmt.Errorf("save state is required")
	}
	if options.SendReply == nil {
		return ChannelConversationState{}, fmt.Errorf("send reply is required")
	}

	var state ChannelConversationState
	if err := ctx.Err(); err != nil {
		return state, err
	}
	peerKey := strings.TrimSpace(options.PeerKey)
	dedupeKey := strings.TrimSpace(options.DedupeKey)
	if isStopCommand(options.Message) {
		return runner.processStopCommand(ctx, options, peerKey, dedupeKey)
	}
	var unlock func()
	if waitForLock {
		var err error
		unlock, err = runner.locker.LockContext(ctx, peerKey)
		if err != nil {
			return state, err
		}
	} else {
		var locked bool
		unlock, locked = runner.locker.TryLock(peerKey)
		if !locked {
			if sendProgress := options.progressSender(); sendProgress != nil {
				// Best-effort busy notice; the caller still gets ErrChannelTurnInProgress.
				_ = sendProgress(ctx, channelTurnInProgressReply)
			}
			return state, ErrChannelTurnInProgress
		}
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return state, err
	}

	var err error
	state, err = options.LoadState()
	if err != nil {
		return ChannelConversationState{}, err
	}
	if dedupeKey != "" && dedupeKey == state.LastCompletedKey {
		return state, nil
	}
	if dedupeKey != "" && dedupeKey == state.PendingKey && state.PendingReply != "" {
		state.PendingReply = SanitizeChannelReply(state.PendingReply)
		if err := options.SendReply(ctx, state.PendingReply); err != nil {
			state.LastError = err.Error()
			// Best-effort persist; the send error below is the one that matters.
			_ = options.SaveState(state)
			return state, err
		}
		state.LastCompletedKey = dedupeKey
		state.PendingKey = ""
		state.PendingReply = ""
		state.LastError = ""
		return state, options.SaveState(state)
	}

	progressWriter := newChannelProgressWriter(ctx, options.progressSender())
	response, err := runner.service.HandleTurnWithOptions(ctx, TurnRequest{SessionID: state.SessionID, Message: options.Message, PeerKey: peerKey, Images: options.Images, ReasoningEffort: agent.DefaultReasoningEffort}, TurnOptions{ProgressWriter: progressWriter, MaxIterations: ChannelMaxIterations(), Stage: options.Stage})
	if err != nil {
		state.LastError = err.Error()
		if response.SessionID != "" {
			state.SessionID = response.SessionID
		}
		notifyErr := notifyChannelTurnFailure(options, err)
		if dedupeKey != "" {
			state.LastCompletedKey = dedupeKey
			state.PendingKey = ""
			state.PendingReply = ""
			return state, errors.Join(err, notifyErr, options.SaveState(state))
		}
		return state, errors.Join(err, notifyErr, options.SaveState(state))
	}

	state.SessionID = response.SessionID
	state.PendingKey = dedupeKey
	state.PendingReply = SanitizeChannelReply(response.Reply)
	state.LastError = ""
	if err := options.SaveState(state); err != nil {
		return state, err
	}
	if err := options.SendReply(ctx, state.PendingReply); err != nil {
		state.LastError = err.Error()
		// Best-effort persist; the send error below is the one that matters.
		_ = options.SaveState(state)
		return state, err
	}

	state.LastCompletedKey = dedupeKey
	state.PendingKey = ""
	state.PendingReply = ""
	state.LastError = ""
	return state, options.SaveState(state)
}

// notifyChannelTurnFailure tells the user a turn failed. A channel can provide
// a dedicated failure sender when progress delivery has different semantics,
// such as iLink's single-use reply token. Other asynchronous channels reuse
// their explicit progress sender, while synchronous callers surface the error
// in their response. Delivery uses a fresh short-lived context because the turn
// context is usually already expired. Cancellation (e.g. shutdown) sends nothing.
func notifyChannelTurnFailure(options ChannelTurnOptions, turnErr error) error {
	if errors.Is(turnErr, context.Canceled) {
		return nil
	}
	sender := options.failureSender()
	if sender == nil {
		return nil
	}
	reply := channelTurnFailedReply
	if errors.Is(turnErr, context.DeadlineExceeded) {
		reply = channelTurnTimedOutReply
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return sender(ctx, reply)
}

// channelStateFuncs adapts a channel-specific chat-state store to the
// LoadState/SaveState callbacks of ChannelTurnOptions, so each channel only
// supplies the field mapping. SaveState reloads before writing to avoid
// clobbering fields the conversation state does not carry.
func channelStateFuncs[S any](
	load func() (S, error),
	get func(S) ChannelConversationState,
	set func(*S, ChannelConversationState),
	save func(S) error,
) (func() (ChannelConversationState, error), func(ChannelConversationState) error) {
	loadState := func() (ChannelConversationState, error) {
		state, err := load()
		if err != nil {
			return ChannelConversationState{}, err
		}
		return get(state), nil
	}
	saveState := func(next ChannelConversationState) error {
		state, err := load()
		if err != nil {
			return err
		}
		set(&state, next)
		return save(state)
	}
	return loadState, saveState
}
