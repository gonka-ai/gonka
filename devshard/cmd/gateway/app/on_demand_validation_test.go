package app

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/env"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/metrics"
	"devshard/cmd/gateway/perf"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/store"
	"devshard/host"
	"devshard/transport"
	"devshard/types"
	"devshard/user"
)

var answeringGroup = []types.SlotAssignment{{SlotID: 0, ValidatorAddress: "executor"}, {SlotID: 1, ValidatorAddress: "other"}}

type answeringSession struct {
	weightlessSession
	finished *atomic.Bool
}

func (answeringSession) SnapshotStateNoInferences() types.EscrowState {
	return types.EscrowState{Phase: types.PhaseActive, Group: answeringGroup, Config: types.SessionConfig{ExecutionTimeout: 1200, InferenceSealGraceSeconds: 3600}}
}

func (s answeringSession) Inference(uint64) (types.InferenceRecord, bool) {
	record := types.InferenceRecord{Status: types.StatusFinished}
	if s.finished.Load() {
		record.ValidatedBy.Set(1)
	}
	return record, true
}

func (answeringSession) RequestValidation(context.Context, int, uint64) (host.OnDemandAnswer, error) {
	return host.OnDemandAnswerTaken, nil
}

func (answeringSession) CollectVerdicts(context.Context, map[uint64]struct{}) (map[string]bool, error) {
	return map[string]bool{"executor": true, "other": true}, nil
}

func startBootStep(t *testing.T, composed *gateway, name string) {
	t.Helper()
	steps := composed.bootSteps(composed, t.Context(), t.Context(), composed.config.Load(), &bootState{})
	at := slices.IndexFunc(steps, func(step bootStep) bool { return step.name == name })
	if at < 0 {
		t.Fatalf("the boot has no step %q", name)
	}
	if err := steps[at].start(); err != nil {
		t.Fatalf("boot step %q = %v, want nil", name, err)
	}
}

// Test flow:
//  1. Compose the gateway with a served escrow and start the service's loop with its boot step on a fake clock, and expect a POST refused while the switch was never set.
//  2. Turn the switch on through the settings route, start a validation, and turn it off again.
//  3. Expect another POST refused with the name of the setting, and GET to read the started validation.
//  4. Let the asked host confirm the answer and expect the loop to finish the validation while the switch is off.
//  5. Turn it on with a whole document, then write one without the field, and expect the POST refused again.
func TestTheSwitchWorksWithoutARestart(t *testing.T) {
	gatewayEnvironment(t)
	t.Setenv("DEVSHARD_ADMIN_API_KEY", routeTestAdminKey)
	synctest.Test(t, func(t *testing.T) {
		values, err := env.Load()
		if err != nil {
			t.Fatalf("env.Load() = %v, want nil", err)
		}
		storageDir := t.TempDir()
		gatewayStore, err := store.Open(storageDir)
		if err != nil {
			t.Fatalf("store.Open() = %v, want nil", err)
		}
		finished := &atomic.Bool{}
		sources := func(endpoints config.Chain, heightSettings config.HeightSync, routePrefix string, adoption *transport.PeerRPCAdoption, timer user.StepTimer) (chainSources, error) {
			opened, err := sessionsReading(gatewayStore, storageDir, chainWithoutADial{})(endpoints, heightSettings, routePrefix, adoption, timer)
			opened.Serving = func(context.Context, string) (registry.EscrowSession, error) {
				return answeringSession{weightlessSession{participants: []string{"participant-A", "participant-B"}}, finished}, nil
			}
			return opened, err
		}
		composed, err := compose(t.Context(), values, storageDir, gatewayStore, sources)
		if err != nil {
			_ = gatewayStore.Close()
			t.Fatalf("compose() = %v, want nil", err)
		}
		t.Cleanup(func() { _ = composed.shutdown(shutdownGracePeriod) })
		if err := composed.escrows.Add(t.Context(), "7", "model-a"); err != nil {
			t.Fatalf("Add() = %v, want nil", err)
		}
		startBootStep(t, composed, "on-demand validation")
		gateway := keyedGateway{t: t, handler: composed.server.Handler}
		const settings, started, another = "/v1/admin/settings", "/v1/admin/devshards/7/validation/40", "/v1/admin/devshards/7/validation/41"
		expectRefused := func() {
			t.Helper()
			if status, body := gateway.admin(http.MethodPost, another, ""); status != http.StatusConflict || !strings.Contains(body, "on_demand_validation_enabled") {
				t.Fatalf("POST with the switch off = %d %s, want 409 that names the setting", status, body)
			}
		}
		expectRefused()

		gateway.requireAdminStatus(http.StatusOK, http.MethodPost, settings, `{"on_demand_validation_enabled":true}`)
		gateway.requireAdminStatus(http.StatusAccepted, http.MethodPost, started, "")
		gateway.requireAdminStatus(http.StatusOK, http.MethodPost, settings, `{"on_demand_validation_enabled":false}`)
		expectRefused()
		if read := gateway.requireAdminStatus(http.StatusOK, http.MethodGet, started, ""); read["state"] != "waiting" {
			t.Fatalf("the started validation reads %v, want waiting", read)
		}
		time.Sleep(time.Minute)
		finished.Store(true)
		time.Sleep(time.Minute)
		synctest.Wait()
		if read := gateway.requireAdminStatus(http.StatusOK, http.MethodGet, started, ""); read["state"] != "valid" {
			t.Fatalf("the started validation ended as %v, want valid", read)
		}

		gateway.requireAdminStatus(http.StatusOK, http.MethodPut, settings, `{"on_demand_validation_enabled":true}`)
		gateway.requireAdminStatus(http.StatusAccepted, http.MethodPost, another, "")
		gateway.requireAdminStatus(http.StatusOK, http.MethodPut, settings, `{}`)
		expectRefused()
	})
}

type settledSession struct{ weightlessSession }

func (settledSession) SnapshotStateNoInferences() types.EscrowState {
	return types.EscrowState{Phase: types.PhaseSettlement}
}

func (settledSession) Inference(uint64) (types.InferenceRecord, bool) {
	return types.InferenceRecord{Status: types.StatusInvalidated}, true
}

func (settledSession) RequestValidation(context.Context, int, uint64) (host.OnDemandAnswer, error) {
	return host.OnDemandAnswerUnavailable, nil
}

func (settledSession) CollectVerdicts(context.Context, map[uint64]struct{}) (map[string]bool, error) {
	return nil, nil
}

// Test flow:
//  1. Store a waiting validation of an escrow whose vote ended during finalize, and publish the escrow with the wiring of the gateway.
//  2. Retire the escrow without running a step.
//  3. Expect the validation final and invalidated, because the closing escrow got its last look.
func TestARetiringEscrowDecidesItsValidations(t *testing.T) {
	configuration := config.Defaults()
	configHolder := config.NewHolder(&configuration)
	gatewayStore, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open() = %v, want nil", err)
	}
	t.Cleanup(func() { _ = gatewayStore.Close() })
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	waiting := store.OnDemandValidation{
		EscrowID: "7", Nonce: 40, State: store.OnDemandWaiting, HostAnswers: map[string]string{}, Requests: 1,
		RequestedAt: now, Deadline: now.Add(time.Hour), UpdatedAt: now,
	}
	if saved, err := gatewayStore.SaveOnDemandValidation(t.Context(), waiting, 0); err != nil || !saved {
		t.Fatalf("SaveOnDemandValidation() = %v, %v, want the row saved", saved, err)
	}

	observer, err := chain.NewPhaseObserver(chain.ObserverConfig{PublicAPIBaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("NewPhaseObserver() = %v, want nil", err)
	}
	onDemand := &onDemandValidations{}
	events := newTestJournal(t)
	escrows, router, _, err := newRouting(routingDeps{
		Sessions: func(context.Context, string) (registry.EscrowSession, error) {
			return settledSession{weightlessSession{participants: []string{"participant-A"}}}, nil
		},
		Capacity:     limits.NewCapacity(func(string, string) bool { return true }),
		Participants: limits.NewParticipantLimiter(limits.ParticipantConfigFromLimits(configuration.Limits), clock),
		Hosts:        perf.NewTracker(configHolder, clock),
		Snapshots:    observer,
		Config:       configHolder,
		Depletion:    &depletionNotice{},
		Finishes:     &finishNotice{},
		Journal:      events,
		OnDemand:     onDemand,
		Now:          clock,
	})
	if err != nil {
		t.Fatalf("newRouting() = %v, want a wired router", err)
	}
	t.Cleanup(func() { _ = escrows.Close() })
	t.Cleanup(router.Stop)
	onDemand.open(&configuration, gatewayStore, escrows, metrics.New(), events, clock)
	if err := escrows.Add(t.Context(), "7", "model-a"); err != nil {
		t.Fatalf("Add() = %v, want nil", err)
	}
	if err := escrows.Retire("7"); err != nil {
		t.Fatalf("Retire() = %v, want nil", err)
	}

	validation, _, err := gatewayStore.FindOnDemandValidation(t.Context(), "7", 40)
	if err != nil || !validation.Final || validation.State != store.OnDemandInvalidated {
		t.Fatalf("validation is %q, final %v, error %v, want a final %q", validation.State, validation.Final, err, store.OnDemandInvalidated)
	}
}
