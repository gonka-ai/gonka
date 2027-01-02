package main

import (
	"context"
	"fmt"

	"common/chain"
	chainbridge "devshard/cmd/devshardd/bridge"
	"devshard/cmd/devshardd/events"
	"devshard/hostevents"

	chaintypes "github.com/productscience/inference/x/inference/types"
)

type chainEventBridge struct {
	listener *events.Listener
	bridge   *chainbridge.ChainBridge
	phase    *chain.Phase
}

// See devshard/docs/devshardd.md#startup-order.
func bootstrapPhase(ctx context.Context, query chain.InferenceClient, phase *chain.Phase) error {
	epochResp, err := query.GetCurrentEpoch(ctx, &chaintypes.QueryGetCurrentEpochRequest{})
	if err != nil {
		return fmt.Errorf("query current epoch: %w", err)
	}
	phase.SetEpoch(epochResp.Epoch)
	return nil
}

func newChainEventBridge(
	ctx context.Context,
	chainRPCURL string,
	chainClient *chain.Client,
	submitter chainbridge.Submitter,
) (*chainEventBridge, error) {
	phase := new(chain.Phase)
	if err := bootstrapPhase(ctx, chainClient.InferenceQueryClient(), phase); err != nil {
		return nil, err
	}
	eventListener := events.NewListener(chainRPCURL)
	br := chainbridge.NewChainBridge(chainClient, submitter)
	br.Subscribe(eventListener)
	return &chainEventBridge{
		listener: eventListener,
		bridge:   br,
		phase:    phase,
	}, nil
}

func (b *chainEventBridge) Bridge() *chainbridge.ChainBridge {
	return b.bridge
}

func (b *chainEventBridge) Phase() *chain.Phase {
	return b.phase
}

func (b *chainEventBridge) OnNewBlock(h events.NewBlockHandler) {
	b.listener.OnNewBlock(h)
}

func (b *chainEventBridge) OnReady(h func(bool)) {
	b.listener.OnReady(h)
}

func (b *chainEventBridge) ListenWarmKeys(p *hostevents.Poller) {
	if b == nil || b.listener == nil {
		return
	}
	b.listener.ListenWarmKeys(p)
}

func (b *chainEventBridge) Start(ctx context.Context) error {
	if err := b.listener.Start(ctx); err != nil && err != context.Canceled {
		return err
	}
	return nil
}
