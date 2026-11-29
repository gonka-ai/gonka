package app

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/env"
	"devshard/cmd/gateway/peerload"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/store/sqlite"
	"devshard/transport"
	"devshard/user"
)

const (
	sharingModel        = "model-a"
	sharingPickDeadline = 5 * time.Second
	sharingHostWeight   = 20_000
)

type advanceLog struct {
	mu      sync.Mutex
	escrows []string
}

func (l *advanceLog) record(escrowID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.escrows = append(l.escrows, escrowID)
}

func (l *advanceLog) first() (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.escrows) == 0 {
		return "", false
	}
	return l.escrows[0], true
}

func (l *advanceLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.escrows = nil
}

type refusingSession struct {
	weightlessSession
	escrowID string
	log      *advanceLog
}

func (s refusingSession) PrepareInferenceFn(user.ParamsForHost) (*user.PreparedInference, error) {
	s.log.record(s.escrowID)
	return nil, errors.New("test session commits nothing")
}

type sharingGateway struct {
	t        *testing.T
	composed *gateway
	handler  keyedGateway
	log      *advanceLog
	loaded   string
	inflight uint32
}

func composeSharingGateway(t *testing.T, hostOf map[string]string) *sharingGateway {
	t.Helper()
	gatewayEnvironment(t)
	signer, err := fixedSigners{}.SignerFor(identityKeyVariable)
	if err != nil {
		t.Fatalf("building signer: %v", err)
	}
	for name, value := range map[string]string{
		"DEVSHARD_ADMIN_API_KEY":         routeTestAdminKey,
		"GATEWAY_PEER_ENABLED":           "true",
		"GATEWAY_PEER_REGISTRY_CONTRACT": "gonka1contract",
		"GATEWAY_PEER_INSTANCE_ID":       "instance-a",
		"GATEWAY_PEER_LISTEN":            "127.0.0.1:0",
		"GATEWAY_PEER_ADVERTISE_URL":     "https://peer.example:8443",
		"GATEWAY_PEER_IDENTITY_KEY_ENV":  identityKeyVariable,
		identityKeyVariable:              signer.PrivateKeyHex(),
	} {
		t.Setenv(name, value)
	}
	values, err := env.Load()
	if err != nil {
		t.Fatalf("loading environment: %v", err)
	}
	storageDir, err := resolveStorageDir(values.StorageDir)
	if err != nil {
		t.Fatalf("resolving storage dir: %v", err)
	}
	gatewayStore, err := sqlite.Open(storageDir)
	if err != nil {
		t.Fatalf("opening store: %v", err)
	}
	log := &advanceLog{}
	sources := func(config.Chain, config.HeightSync, string, *transport.PeerRPCAdoption, user.StepTimer) (chainSources, error) {
		return chainSources{
			Serving: func(_ context.Context, escrowID string) (registry.EscrowSession, error) {
				return refusingSession{weightlessSession: weightlessSession{participants: []string{hostOf[escrowID]}}, escrowID: escrowID, log: log}, nil
			},
			ReadOnly:  readOnlySessions(gatewayStore, storageDir, nil),
			Reader:    chainWithoutADial{},
			Transport: chainWithoutADial{},
			Registry:  countingRegistry{reads: new(int)},
		}, nil
	}
	composed, err := compose(t.Context(), values, storageDir, gatewayStore, sources)
	if err != nil {
		gatewayStore.Close()
		t.Fatalf("compose(): %v", err)
	}
	t.Cleanup(func() {
		if err := composed.shutdown(shutdownGracePeriod); err != nil {
			t.Errorf("shutdown(): %v", err)
		}
	})
	return &sharingGateway{t: t, composed: composed, handler: keyedGateway{t: t, handler: composed.server.Handler}, log: log}
}

func (g *sharingGateway) publish(hostOf map[string]string, load map[string]int) {
	g.t.Helper()
	weights := map[string]float64{}
	for _, host := range hostOf {
		weights[host] = sharingHostWeight
	}
	g.composed.capacity.Update(chain.PhaseSnapshot{
		Models:                map[string]chain.ModelParams{sharingModel: {}},
		CurrentWeightsByModel: map[string]map[string]float64{sharingModel: weights},
		FullWeightsByModel:    map[string]map[string]float64{sharingModel: weights},
	})
	for escrowID := range hostOf {
		if err := g.composed.escrows.Add(g.t.Context(), escrowID, sharingModel); err != nil {
			g.t.Fatalf("Add(%s): %v", escrowID, err)
		}
	}
	for _, candidate := range g.composed.escrows.Candidates(sharingModel) {
		for range load[candidate.ID] {
			release, held := candidate.Hold()
			if !held {
				g.t.Fatalf("escrow %s refused a hold", candidate.ID)
			}
			g.t.Cleanup(release)
		}
	}
}

func (g *sharingGateway) peerLoads(host string, inflight uint32) {
	g.loaded, g.inflight = host, inflight
	g.reportPeerLoad()
}

func (g *sharingGateway) reportPeerLoad() {
	g.composed.peers.View().Store(
		peerload.PeerID{Address: "gonka1peer", Instance: "other"},
		[]peerload.HostLoad{{Participant: g.loaded, Model: sharingModel, InflightRequests: g.inflight}},
		time.Now().UnixMilli(),
	)
}

func (g *sharingGateway) firstChoice() string {
	g.t.Helper()
	g.reportPeerLoad()
	g.log.reset()
	ctx, cancel := context.WithTimeout(g.t.Context(), sharingPickDeadline)
	defer cancel()
	if _, err := g.composed.router.Pick(ctx, scheduler.RequestProfile{Model: sharingModel, InputTokens: 4}); err == nil {
		g.t.Fatal("Pick() succeeded over sessions that commit nothing")
	}
	escrowID, advanced := g.log.first()
	if !advanced {
		g.t.Fatal("no escrow was asked for a nonce")
	}
	return escrowID
}

func (g *sharingGateway) setSharing(on bool) {
	g.t.Helper()
	g.handler.requireAdminStatus(http.StatusOK, http.MethodPost, "/v1/admin/settings", `{"peer_load_sharing_enabled":`+strconv.FormatBool(on)+`}`)
}

// Test flow:
//  1. Compose one gateway with the peer channel on and two escrows, the first carrying 3 requests in flight over a host a peer reports 4 requests on, the second 4 over a host nobody loads, both hosts earning ten concurrent requests.
//  2. Pick with the switch at its default and assert the lighter first escrow is asked for the nonce.
//  3. Set `peer_load_sharing_enabled` true through the admin settings and assert the next pick goes to the second escrow, with no restart.
//  4. Set the key false through the admin settings and assert the next pick is the first escrow again.
//  5. Set it true again, then replace the whole settings document with an empty one so the override is gone, and assert the next pick falls back to the first escrow, the environment's default.
func TestFlippingPeerLoadSharingThroughTheAdminSettingsChangesRoutingAtTheNextPick(t *testing.T) {
	hostOf := map[string]string{"escrow-1": "host-1", "escrow-2": "host-2"}
	gateway := composeSharingGateway(t, hostOf)
	gateway.publish(hostOf, map[string]int{"escrow-1": 3, "escrow-2": 4})
	gateway.peerLoads("host-1", 4)

	if got := gateway.firstChoice(); got != "escrow-1" {
		t.Fatalf("first choice with the switch at its default = %s, want escrow-1", got)
	}
	gateway.setSharing(true)
	if got := gateway.firstChoice(); got != "escrow-2" {
		t.Fatalf("first choice after the switch was set on = %s, want escrow-2, away from the host a peer loads", got)
	}
	gateway.setSharing(false)
	if got := gateway.firstChoice(); got != "escrow-1" {
		t.Fatalf("first choice after the switch was set off = %s, want escrow-1 again", got)
	}
	gateway.setSharing(true)
	if got := gateway.firstChoice(); got != "escrow-2" {
		t.Fatalf("first choice after the switch was set on again = %s, want escrow-2", got)
	}
	gateway.handler.requireAdminStatus(http.StatusOK, http.MethodPut, "/v1/admin/settings", `{}`)
	if got := gateway.firstChoice(); got != "escrow-1" {
		t.Fatalf("first choice after the override was removed = %s, want escrow-1, the environment's default", got)
	}
}
