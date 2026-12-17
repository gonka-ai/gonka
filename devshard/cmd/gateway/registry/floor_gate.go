package registry

import (
	"context"

	"devshard/types"
	"devshard/user"
)

// HandleOption configures one session handle.
type HandleOption func(*sessionHandle)

// WithChatFloorGate holds a floor-requiring session's first inference until its floor opens: see README.md, "The first-inference floor gate".
func WithChatFloorGate() HandleOption {
	return func(handle *sessionHandle) { handle.chatGated = types.StartRequiresFloor(handle.protocolVersion) }
}

// WithUsageAllowance pins the model allowance used to judge this session's served streams.
func WithUsageAllowance(allowance types.UsageAllowance) HandleOption {
	return func(handle *sessionHandle) { handle.usageAllowance = allowance }
}

type chatFloorSession interface {
	ChatFloorOpen() bool
	AwaitChatFloor(ctx context.Context) error
}

func (h sessionHandle) ChatFloorOpen() bool {
	return !h.chatGated || h.HeightSeedStatus().State == user.HeightSeedStateOK
}

func (h sessionHandle) AwaitChatFloor(ctx context.Context) error {
	if !h.chatGated {
		return nil
	}
	return h.WaitFloorChat(ctx)
}

func (h sessionHandle) AwaitWarmupFloor(ctx context.Context) error {
	if !h.chatGated {
		return nil
	}
	return h.WaitFloorWarmup(ctx)
}

func (s nonceStream) ChatFloorOpen() bool {
	gate, gated := s.session.(chatFloorSession)
	return !gated || gate.ChatFloorOpen()
}

func (s nonceStream) AwaitChatFloor(ctx context.Context) error {
	gate, gated := s.session.(chatFloorSession)
	if !gated {
		return nil
	}
	return gate.AwaitChatFloor(ctx)
}
