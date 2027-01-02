package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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
	sharingModel          = "model-a"
	sharingPickDeadline   = 5 * time.Second
	sharingHostWeight     = 20_000
	sharingBlockHeight    = 1000
	sharingPoCStartHeight = 900
	sharingEpochIndex     = 1

	sharingEpochPath        = "/v1/epochs/latest"
	sharingParticipantsPath = "/v1/epochs/current/participants"
)

var sharingTimeslots = []bool{true, true}

type publicAPIStandIn map[string]any

func (answers publicAPIStandIn) RoundTrip(request *http.Request) (*http.Response, error) {
	answer, known := answers[request.URL.Path]
	if !known {
		answer = struct{}{}
	}
	body, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)), Request: request}, nil
}

func sharingPublicAPI(hostOf map[string]string) *http.Client {
	type mlNode struct {
		NodeID             string `json:"node_id"`
		TimeslotAllocation []bool `json:"timeslot_allocation"`
		PoCWeight          uint64 `json:"poc_weight"`
	}
	type modelNodes struct {
		MLNodes []mlNode `json:"ml_nodes"`
	}
	type participant struct {
		Index   string       `json:"index"`
		Models  []string     `json:"models"`
		MLNodes []modelNodes `json:"ml_nodes"`
	}
	participants := make([]participant, 0, len(hostOf))
	for _, host := range hostOf {
		participants = append(participants, participant{Index: host, Models: []string{sharingModel}, MLNodes: []modelNodes{{MLNodes: []mlNode{{NodeID: host + "-node", TimeslotAllocation: sharingTimeslots, PoCWeight: sharingHostWeight}}}}})
	}
	return &http.Client{Transport: publicAPIStandIn{
		sharingEpochPath:        map[string]any{"block_height": sharingBlockHeight, "phase": string(chain.EpochPhaseInference), "latest_epoch": map[string]any{"index": sharingEpochIndex, "poc_start_block_height": sharingPoCStartHeight}},
		sharingParticipantsPath: map[string]any{"active_participants": map[string]any{"participants": participants}},
	}}
}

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

func (s refusingSession) SealedInferences() int { return 1 }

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
		"DEVSHARD_PUBLIC_API":            "http://public-api.example",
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
			PublicAPI: sharingPublicAPI(hostOf),
			Reader:    chainServingModels{models: map[string]chain.ModelParams{sharingModel: {}}},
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
	g.awaitObservedWeights(len(hostOf))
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

func (g *sharingGateway) awaitObservedWeights(hosts int) {
	g.t.Helper()
	weighed := make(chan struct{}, 1)
	defer g.composed.observer.Subscribe(func(snapshot chain.PhaseSnapshot) {
		if len(snapshot.CurrentWeightsByModel[sharingModel]) == hosts {
			select {
			case weighed <- struct{}{}:
			default:
			}
		}
	})()
	g.composed.observer.Start(g.t.Context())
	select {
	case <-weighed:
		g.composed.observer.Stop()
	case <-time.After(sharingPickDeadline):
		g.t.Fatalf("the chain observer did not publish weights for %d hosts within %v", hosts, sharingPickDeadline)
	}
}

func (g *sharingGateway) peerLoads(host string, inflight uint32) {
	g.loaded, g.inflight = host, inflight
	g.reportPeerLoad()
}

func (g *sharingGateway) reportPeerLoad() {
	g.composed.peers.View().Store(
		peerload.PeerID{Address: "gonka1peer", Instance: "other"},
		[]peerload.HostLoad{{Participant: g.loaded, Model: sharingModel, InflightOutputTokens: g.inflight}},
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
//  1. Compose one gateway with the peer channel on and two escrows, the first carrying 3 requests in flight over a host a peer reports two fifths of the output window on, the second 4 over a host nobody loads, both hosts earning the same windows, with the weights reaching the gateway through its chain observer reading a stand-in public API.
//  2. Pick with the switch at its default and assert the lighter first escrow is asked for the nonce.
//  3. Set `peer_load_sharing_enabled` true through the admin settings and assert the next pick goes to the second escrow, with no restart.
//  4. Set the key false through the admin settings and assert the next pick is the first escrow again.
//  5. Set it true again, then replace the whole settings document with an empty one so the override is gone, and assert the next pick falls back to the first escrow, the environment's default.
func TestFlippingPeerLoadSharingThroughTheAdminSettingsChangesRoutingAtTheNextPick(t *testing.T) {
	hostOf := map[string]string{"escrow-1": "host-1", "escrow-2": "host-2"}
	gateway := composeSharingGateway(t, hostOf)
	gateway.publish(hostOf, map[string]int{"escrow-1": 3, "escrow-2": 4})
	gateway.peerLoads("host-1", 104_858)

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
