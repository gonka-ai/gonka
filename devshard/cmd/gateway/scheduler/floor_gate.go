package scheduler

import (
	"context"
	"errors"
)

type floorGatedSession interface {
	ChatFloorOpen() bool
	AwaitChatFloor(ctx context.Context) error
}

func chatFloorOpen(candidate Escrow) bool {
	gated, holds := candidate.Session.(floorGatedSession)
	return !holds || gated.ChatFloorOpen()
}

func awaitChatFloor(ctx context.Context, candidate Escrow) error {
	gated, holds := candidate.Session.(floorGatedSession)
	if !holds {
		return nil
	}
	err := gated.AwaitChatFloor(ctx)
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	return err
}
