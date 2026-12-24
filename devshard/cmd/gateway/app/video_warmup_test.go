package app

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/env"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/store"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/transport"
	"devshard/user"
)

const (
	warmedVideoModel  = "wan"
	warmedVideoEscrow = "7"
	warmedDeposit     = 1_000_000
	warmupStepLimit   = 10 * time.Second
)

type taughtHost struct{ taught chan struct{} }

func (h taughtHost) Send(_ context.Context, request host.HostRequest, _ io.Writer, _ func(*host.HostResponse)) (*host.HostResponse, error) {
	select {
	case h.taught <- struct{}{}:
	default:
	}
	return &host.HostResponse{Nonce: request.Nonce}, nil
}

type orderedWhileSeeding struct {
	registry.EscrowSession
	probed chan struct{}
}

func (s orderedWhileSeeding) WaitHeightSeedReady(context.Context) error {
	_, err := s.EscrowSession.PrepareInferenceFn(func(user.HostBinding) (user.InferenceParams, bool, context.Context, error) {
		return user.InferenceParams{Model: warmedVideoModel, Prompt: testutil.TestPrompt, InputLength: uint64(len(testutil.TestPrompt)), MaxTokens: testutil.TestMaxTokens, StartedAt: 1}, false, nil, nil
	})
	return err
}

func (s orderedWhileSeeding) PrepareInferenceFn(user.ParamsForHost) (*user.PreparedInference, error) {
	close(s.probed)
	return nil, errors.New("a video engine answers no chat")
}

func newWarmedVideoSession(t *testing.T, client user.HostClient) registry.EscrowSession {
	t.Helper()
	signer, creator, verifier := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), signing.NewSecp256k1Verifier()
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{signer})
	machine := statetest.MustStateMachine(t, warmedVideoEscrow, testutil.DefaultConfig(len(group)), group, warmedDeposit, creator.Address(), verifier)
	session, err := user.NewSession(machine, creator, warmedVideoEscrow, group, []user.HostClient{client}, verifier)
	if err != nil {
		t.Fatalf("NewSession() = %v", err)
	}
	return registry.NewSessionHandle(session, machine)
}

// Test flow:
//  1. Compose the gateway over a real session, switch video generation on for a model and publish an escrow of it.
//  2. Take one order while the warmup waits for the seed.
//  3. Assert the warmup sends that order's diff to the group and asks the session for no nonce of its own.
func TestTheComposedWarmupSendsNoChatToAVideoModel(t *testing.T) {
	gatewayEnvironment(t)
	values, err := env.Load()
	if err != nil {
		t.Fatalf("env.Load() = %v", err)
	}
	storageDir, err := resolveStorageDir(values.StorageDir)
	if err != nil {
		t.Fatalf("resolveStorageDir() = %v", err)
	}
	gatewayStore, err := store.Open(storageDir)
	if err != nil {
		t.Fatalf("store.Open() = %v", err)
	}
	if err := gatewayStore.UpsertModelFilter(t.Context(), store.ModelFilterRow{Model: warmedVideoModel, Preset: string(filters.PresetDefault), FiltersJSON: `{"video_generation":"allow"}`}); err != nil {
		t.Fatalf("UpsertModelFilter() = %v", err)
	}
	client := taughtHost{taught: make(chan struct{}, 1)}
	session := orderedWhileSeeding{EscrowSession: newWarmedVideoSession(t, client), probed: make(chan struct{})}
	sources := func(config.Chain, config.HeightSync, string, *transport.PeerRPCAdoption, user.StepTimer) (chainSources, error) {
		return chainSources{
			Serving:   func(context.Context, string) (registry.EscrowSession, error) { return session, nil },
			ReadOnly:  readOnlySessions(gatewayStore, storageDir),
			Reader:    chainWithoutADial{},
			Transport: chainWithoutADial{},
		}, nil
	}
	composed, err := compose(t.Context(), values, storageDir, gatewayStore, sources)
	if err != nil {
		gatewayStore.Close()
		t.Fatalf("compose() = %v", err)
	}
	t.Cleanup(func() { _ = composed.shutdown(shutdownGracePeriod) })
	composed.warmup.Start(t.Context())
	if err := composed.escrows.Add(t.Context(), warmedVideoEscrow, warmedVideoModel); err != nil {
		t.Fatalf("Add() = %v", err)
	}

	select {
	case <-client.taught:
	case <-session.probed:
		t.Fatal("the warmup asked for a nonce to probe a model that makes videos")
	case <-time.After(warmupStepLimit):
		t.Fatalf("the warmup neither taught the group nor probed within %v", warmupStepLimit)
	}
}
