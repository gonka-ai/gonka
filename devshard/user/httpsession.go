package user

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/heightsync"
	"devshard/host"
	"devshard/logging"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/transport"
	"devshard/types"
)

// HTTPSessionConfig holds the parameters needed to create an HTTP-backed user session.
type HTTPSessionConfig struct {
	PrivateKeyHex    string
	EscrowID         string
	Bridge           bridge.MainnetBridge
	StoragePath      string                          // SQLite path for session persistence; default ~/.cache/gonka/devshard-<escrowID>
	StreamCallback   func(nonce uint64, line string) // optional: receives raw SSE data lines during inference
	RoutePrefix      string                          // HTTP path prefix used to reach hosts; default devshard.DefaultRoutePrefix()
	RequestAdmission transport.RequestAdmissionController
	// RequireHeightSeed joins the old seed-RPC loop on recover. The floor chat
	// gate does not read it.
	RequireHeightSeed bool
	// DisableHeightSyncHeartbeat skips the quiet-session cadence. The gateway
	// leaves this false. Tests set it when one session must not tick.
	DisableHeightSyncHeartbeat bool
	// OpenAbsentHostsAsDeadSlots opens the session when a group member is absent from the chain, its slot failing every
	// call with ErrHostAbsentFromChain, instead of a lazy slot that looks the host up again on every use.
	OpenAbsentHostsAsDeadSlots bool
	StepTimer                  StepTimer
	// QuietSettleDelay overrides DefaultQuietSettleDelay for leftover
	// receipt/Finish compose. Zero keeps the session default (5m). The
	// gateway sets this from DEVSHARD_QUIET_SETTLE_DELAY (testenv: 5s).
	QuietSettleDelay time.Duration
	// ExtraClientConfig: its HeightSync fields reach each host client; the whole config reaches SelectTransport.
	ExtraClientConfig *transport.ClientConfig
	// Heartbeat overlays compiled height-sync scheduling knobs. Nil keeps defaults.
	Heartbeat *heightsync.HeartbeatConfig

	HeaderTimes state.HeaderTimeSource
	// Escrow is an optional pre-fetched chain escrow. When set, NewHTTPSession
	// skips Bridge.GetEscrow and builds the group from this value.
	Escrow *bridge.EscrowInfo
	// WarmKeys is the sequencer's grant source for warm-key bind and revoke
	// proposals. Nil uses Bridge when it implements
	// bridge.WarmKeyGrantSource, and proposes nothing otherwise.
	WarmKeys bridge.WarmKeyGrantSource
	// Optional bind-time timeout overrides. These are mainly for integration
	// harnesses that need protocol timeouts shorter than production defaults.
	RefusalTimeoutSeconds   *int64
	ExecutionTimeoutSeconds *int64
}

// hostClientConfig is the transport config one host client runs with.
func hostClientConfig(
	cfg HTTPSessionConfig,
	routePrefix, validatorAddress string,
	sharedPeerTips *transport.HeightSyncPeerTips,
) transport.ClientConfig {
	clientConfig := transport.DefaultClientConfig()
	if cfg.StreamCallback != nil {
		clientConfig.StreamCallback = cfg.StreamCallback
	}
	clientConfig.RoutePrefix = routePrefix
	if cfg.RequestAdmission != nil {
		clientConfig.ParticipantKey = validatorAddress
		clientConfig.Admission = cfg.RequestAdmission
	}
	if cfg.ExtraClientConfig != nil {
		clientConfig.AllowRetiredHTTPSession = cfg.ExtraClientConfig.AllowRetiredHTTPSession
		if cfg.ExtraClientConfig.HeightSync != nil {
			clientConfig.HeightSync = cfg.ExtraClientConfig.HeightSync
			clientConfig.HeightSyncPeerTips = sharedPeerTips
		}
		if cfg.ExtraClientConfig.HeightSyncLogOracle != nil {
			clientConfig.HeightSyncLogOracle = cfg.ExtraClientConfig.HeightSyncLogOracle
		}
		if cfg.ExtraClientConfig.HeightSyncRequestMutateHook != nil {
			clientConfig.HeightSyncRequestMutateHook = cfg.ExtraClientConfig.HeightSyncRequestMutateHook
		}
	}
	return clientConfig
}

// ErrHostAbsentFromChain is every call to a group member the chain no longer lists.
var ErrHostAbsentFromChain = errors.New("host is absent from the chain")

// absentHostClient stands in for a group member the chain no longer lists, so the escrow keeps serving on the rest of its group.
type absentHostClient struct {
	address string
}

func (c absentHostClient) Send(context.Context, host.HostRequest, io.Writer, func(*host.HostResponse)) (*host.HostResponse, error) {
	return nil, fmt.Errorf("host %s: %w", c.address, ErrHostAbsentFromChain)
}

func asHostClient(v any) HostClient {
	if v == nil {
		return nil
	}
	if hc, ok := v.(HostClient); ok {
		return hc
	}
	panic(fmt.Sprintf("SelectTransport returned %T, not HostClient", v))
}

func deferredWarmKeyResolver(resolve state.WarmKeyResolver) (state.WarmKeyResolver, func()) {
	var recoveryComplete atomic.Bool
	resolver := func(warmAddr, coldAddr string) (bool, error) {
		if !recoveryComplete.Load() {
			return false, nil
		}
		return resolve(warmAddr, coldAddr)
	}
	return resolver, func() { recoveryComplete.Store(true) }
}

func resolveHTTPSessionStoragePath(escrowID, configured string) string {
	if configured != "" {
		return configured
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/tmp"
	}
	return filepath.Join(home, ".cache", "gonka", fmt.Sprintf("devshard-%s", escrowID))
}

// LocalSessionConfig holds the parameters needed to rehydrate a user Session
// from local storage, without host clients. V7 warm-key history additionally
// needs a complete historical grant source, which may query the chain.
type LocalSessionConfig struct {
	PrivateKeyHex string
	EscrowID      string
	StoragePath   string
	HeaderTimes   state.HeaderTimeSource
	WarmKeys      bridge.WarmKeyGrantSource
}

// NewLocalSession rehydrates a Session from local SQLite storage without
// host clients. It can answer read-only queries (state, status, debug, settlement
// build) but cannot dispatch new inferences. Callers own the returned
// Session and must Close it when done, which also closes the underlying
// storage handle.
//
// V7 warm-key replay and snapshot restore use WarmKeys to check the grant at
// the persisted checkpoint, just as active session recovery does. Missing or
// unavailable evidence still refuses recovery. No live binding proposals or
// inference routing are installed on this read-only session.
func NewLocalSession(cfg LocalSessionConfig) (*Session, *state.StateMachine, error) {
	if strings.TrimSpace(cfg.StoragePath) == "" {
		return nil, nil, fmt.Errorf("local session requires a storage path")
	}
	signer, err := signing.SignerFromHex(cfg.PrivateKeyHex)
	if err != nil {
		return nil, nil, fmt.Errorf("create signer: %w", err)
	}
	verifier := signing.NewSecp256k1Verifier()

	store, err := storage.NewSQLite(cfg.StoragePath)
	if err != nil {
		return nil, nil, fmt.Errorf("open storage: %w", err)
	}
	meta, err := store.GetSessionMeta(cfg.EscrowID)
	if err != nil {
		store.Close()
		return nil, nil, fmt.Errorf("get session meta: %w", err)
	}
	// No host clients: read-only sessions never dispatch inferences. The
	// slice length must match the group so NewSession's invariant holds.
	clients := make([]HostClient, len(meta.Group))
	var smOpts []state.SMOption
	if cfg.HeaderTimes != nil {
		smOpts = append(smOpts, state.WithHeaderTimes(cfg.HeaderTimes))
	}
	smOpts = append(smOpts, state.WithStampWallClock(time.Now))
	if cfg.WarmKeys != nil {
		smOpts = append(smOpts, state.WithWarmKeyConfirmer(func(cold, warm string, id uint64) error {
			return bridge.ConfirmWarmKeyBind(cfg.WarmKeys, cold, warm, id)
		}))
		smOpts = append(smOpts, state.WithWarmKeyHeightChecker(func(cold, warm string, id uint64, height int64, at time.Time) (bool, error) {
			return bridge.CheckWarmKeyAtHeight(cfg.WarmKeys, cold, warm, id, height, at)
		}))
	}
	session, sm, err := RecoverSession(store, signer, verifier, cfg.EscrowID, "", meta.Group, clients, smOpts...)
	if err != nil {
		store.Close()
		return nil, nil, fmt.Errorf("recover session: %w", err)
	}
	return session, sm, nil
}

// NewHTTPSession creates a user Session wired with HTTP clients to real dapi hosts.
// It queries the bridge for escrow and group info, then creates transport clients
// for each slot.
func NewHTTPSession(cfg HTTPSessionConfig) (*Session, *state.StateMachine, error) {
	cfg.RoutePrefix = strings.TrimSpace(cfg.RoutePrefix)
	if cfg.RoutePrefix == "" {
		return nil, nil, fmt.Errorf("RoutePrefix is required; use /devshard/{version}")
	}
	if err := devshardpkg.ValidateEscrowID(cfg.EscrowID); err != nil {
		return nil, nil, err
	}

	signer, err := signing.SignerFromHex(cfg.PrivateKeyHex)
	if err != nil {
		return nil, nil, fmt.Errorf("create signer: %w", err)
	}
	verifier := signing.NewSecp256k1Verifier()

	routePrefix := devshardpkg.NormalizeRoutePrefix(cfg.RoutePrefix)
	sessionVersion, err := devshardpkg.VersionForRoutePrefix(routePrefix)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve route version: %w", err)
	}

	escrow := cfg.Escrow
	if escrow == nil {
		fetched, fetchErr := cfg.Bridge.GetEscrow(cfg.EscrowID)
		if fetchErr != nil {
			return nil, nil, fmt.Errorf("get escrow: %w", fetchErr)
		}
		escrow = fetched
	}
	group, err := bridge.BuildGroupFromEscrow(escrow)
	if err != nil {
		return nil, nil, fmt.Errorf("build group: %w", err)
	}

	config := bridge.SessionConfigAtBind(len(group), escrow)
	if cfg.RefusalTimeoutSeconds != nil {
		config.RefusalTimeout = *cfg.RefusalTimeoutSeconds
	}
	if cfg.ExecutionTimeoutSeconds != nil {
		config.ExecutionTimeout = *cfg.ExecutionTimeoutSeconds
	}
	config = types.NormalizeSessionConfig(config, len(group))

	storagePath := resolveHTTPSessionStoragePath(cfg.EscrowID, cfg.StoragePath)
	if err := os.MkdirAll(filepath.Dir(storagePath), 0755); err != nil {
		return nil, nil, fmt.Errorf("create storage dir: %w", err)
	}
	sqlStore, err := storage.NewSQLite(storagePath)
	if err != nil {
		return nil, nil, fmt.Errorf("open storage: %w", err)
	}

	clients := make([]HostClient, len(group))
	participantKeys := make([]string, len(group))
	var sharedPeerTips *transport.HeightSyncPeerTips
	if cfg.ExtraClientConfig != nil && cfg.ExtraClientConfig.HeightSync != nil {
		if cfg.ExtraClientConfig.HeightSyncPeerTips != nil {
			sharedPeerTips = cfg.ExtraClientConfig.HeightSyncPeerTips
		} else {
			sharedPeerTips = transport.NewHeightSyncPeerTips()
		}
	}
	endpoints := transport.RPCEndpointsFromEnv()
	if cfg.ExtraClientConfig != nil && !cfg.ExtraClientConfig.RPCEndpoints.Empty() {
		if cfg.ExtraClientConfig.AllowRetiredHTTPSession {
			endpoints = cfg.ExtraClientConfig.RPCEndpoints
		} else {
			endpoints = transport.ResolveRPCEndpoints(cfg.ExtraClientConfig.RPCEndpoints)
		}
	}
	build := func(addr string) (HostClient, error) {
		info, err := cfg.Bridge.GetHostInfo(addr)
		if err != nil {
			err = fmt.Errorf("get host info for %s: %w", addr, err)
		} else if info == nil || strings.TrimSpace(info.URL) == "" {
			err = fmt.Errorf("host %s: %w", addr, transport.ErrPeerURLMissing)
		}
		if err != nil && cfg.OpenAbsentHostsAsDeadSlots && errors.Is(err, bridge.ErrParticipantNotFound) {
			logging.Warn("group member is absent from the chain; its slot fails every call", "subsystem", "session",
				"escrow", cfg.EscrowID, "host", addr)
			return absentHostClient{address: addr}, nil
		}
		if err != nil {
			logging.Warn("host client unresolved; retried on next use", "subsystem", "session",
				"escrow", cfg.EscrowID, "participant", addr, "error", err)
			return nil, err
		}
		httpClient := transport.NewHTTPClient(strings.TrimSpace(info.URL), cfg.EscrowID, signer,
			hostClientConfig(cfg, routePrefix, addr, sharedPeerTips))
		return asHostClient(transport.SelectTransport(httpClient, addr, endpoints, cfg.ExtraClientConfig)), nil
	}
	clientCache, err := openHostClients(cfg.EscrowID, group, build)
	if err != nil {
		sqlStore.Close()
		return nil, nil, err
	}
	for i, slot := range group {
		participantKeys[i] = slot.ValidatorAddress
		clients[i] = clientCache[slot.ValidatorAddress]
	}

	// Check if there is an existing session to recover from.
	_, metaErr := sqlStore.GetSessionMeta(cfg.EscrowID)
	if metaErr == nil {
		warmKeyResolver, enableWarmKeyResolver := deferredWarmKeyResolver(bridge.ApplyWarmKeyCheck(cfg.Bridge))
		session, recSM, recErr := RecoverSession(sqlStore, signer, verifier, cfg.EscrowID, sessionVersion, group, clients,
			httpSessionSMOpts(cfg, state.WithWarmKeyResolver(warmKeyResolver))...,
		)
		if recErr != nil {
			closeHostClients(hostClientsFromCache(clientCache))
			sqlStore.Close()
			return nil, nil, fmt.Errorf("recover session: %w", recErr)
		}
		enableWarmKeyResolver()
		if src := cfg.warmKeySource(); src != nil {
			session.SetWarmKeyGrantSource(src)
		}
		session.SetParticipantKeys(participantKeys)
		session.SetRequireHeightSeed(cfg.RequireHeightSeed)
		session.SetDisableHeightSyncHeartbeat(cfg.DisableHeightSyncHeartbeat)
		session.SetStepTimer(cfg.StepTimer)
		if cfg.QuietSettleDelay > 0 {
			session.SetQuietSettleDelay(cfg.QuietSettleDelay)
		}
		if cfg.ExtraClientConfig != nil && cfg.ExtraClientConfig.HeightSync != nil {
			hs := cfg.ExtraClientConfig.HeightSync
			session.SetHeightSyncCadence(hs.K(), hs.SlotsNum())
		}
		session.SetHeightSyncPeerTips(sharedPeerTips)
		return session, recSM, nil
	}
	if !errors.Is(metaErr, storage.ErrSessionNotFound) {
		closeHostClients(hostClientsFromCache(clientCache))
		sqlStore.Close()
		return nil, nil, fmt.Errorf("check existing session: %w", metaErr)
	}

	if createErr := sqlStore.CreateSession(storage.CreateSessionParams{
		EscrowID:       cfg.EscrowID,
		EpochID:        escrow.EpochID,
		Version:        sessionVersion,
		CreatorAddr:    escrow.CreatorAddress,
		Config:         config,
		Group:          group,
		InitialBalance: escrow.Amount,
	}); createErr != nil {
		closeHostClients(hostClientsFromCache(clientCache))
		sqlStore.Close()
		return nil, nil, fmt.Errorf("create storage session: %w", createErr)
	}

	sm, err := state.NewStateMachine(cfg.EscrowID, config, group, escrow.Amount, escrow.CreatorAddress, verifier, sqlStore,
		httpSessionSMOpts(cfg, state.WithWarmKeyResolver(bridge.ApplyWarmKeyCheck(cfg.Bridge)), state.WithVersion(sessionVersion))...,
	)
	if err != nil {
		closeHostClients(hostClientsFromCache(clientCache))
		sqlStore.Close()
		return nil, nil, fmt.Errorf("create state machine: %w", err)
	}

	session, err := NewSession(sm, signer, cfg.EscrowID, group, clients, verifier, httpSessionOpts(cfg, WithStorage(sqlStore))...)
	if err != nil {
		closeHostClients(hostClientsFromCache(clientCache))
		sqlStore.Close()
		return nil, nil, fmt.Errorf("create session: %w", err)
	}
	session.SetParticipantKeys(participantKeys)
	if cfg.ExtraClientConfig != nil && cfg.ExtraClientConfig.HeightSync != nil {
		hs := cfg.ExtraClientConfig.HeightSync
		session.SetHeightSyncCadence(hs.K(), hs.SlotsNum())
	}
	session.SetHeightSyncPeerTips(sharedPeerTips)

	return session, sm, nil
}

// hostLookupOpenWait bounds how long opening a session waits for its hosts'
// URL lookups, which all run at once. A host still unresolved after it opens
// lazily and keeps its lookup running.
var hostLookupOpenWait = transport.DefaultLazyWait

// openHostClients builds one client per distinct participant in group. A
// participant whose lookup fails transiently, publishes no URL, or outlasts
// hostLookupOpenWait does not fail the session: it gets a lazyHostClient that
// resolves on use, which the gateway's chat picker skips until then. A
// participant absent from the chain (bridge.ErrParticipantNotFound) opens the
// same way, so the escrow serves on the rest of its group and takes the host
// back once the chain lists it again.
func openHostClients(escrowID string, group []types.SlotAssignment, build func(addr string) (HostClient, error)) (map[string]HostClient, error) {
	lazies := make(map[string]*transport.Lazy[HostClient], len(group))
	for _, slot := range group {
		addr := slot.ValidatorAddress
		if _, ok := lazies[addr]; ok {
			continue
		}
		lazies[addr] = transport.NewLazy(func() (HostClient, error) { return build(addr) }, releaseHostClient, 0, 0)
	}

	ctx, cancel := context.WithTimeout(context.Background(), hostLookupOpenWait)
	defer cancel()
	var wg sync.WaitGroup
	for _, l := range lazies {
		wg.Add(1)
		go func(l *transport.Lazy[HostClient]) {
			defer wg.Done()
			_, _ = l.Get(ctx)
		}(l)
	}
	wg.Wait()

	out := make(map[string]HostClient, len(lazies))
	var unresolved []string
	for addr, l := range lazies {
		if hc, ok := l.Peek(); ok {
			out[addr] = hc
			continue
		}
		out[addr] = newLazyHostClient(l)
		unresolved = append(unresolved, addr)
	}
	if len(unresolved) > 0 {
		sort.Strings(unresolved)
		logging.Warn("session opened with unresolved hosts", "subsystem", "session",
			"escrow", escrowID, "unresolved", strings.Join(unresolved, ","), "participants", len(lazies))
	}
	return out, nil
}

func hostClientsFromCache(cache map[string]HostClient) []HostClient {
	out := make([]HostClient, 0, len(cache))
	for _, c := range cache {
		out = append(out, c)
	}
	return out
}

func httpSessionSMOpts(cfg HTTPSessionConfig, extra ...state.SMOption) []state.SMOption {
	if src := cfg.warmKeySource(); src != nil {
		extra = append(extra, state.WithWarmKeyConfirmer(func(cold, warm string, id uint64) error { return bridge.ConfirmWarmKeyBind(src, cold, warm, id) }))
		extra = append(extra, state.WithWarmKeyHeightChecker(func(cold, warm string, id uint64, height int64, t time.Time) (bool, error) {
			return bridge.CheckWarmKeyAtHeight(src, cold, warm, id, height, t)
		}))
	}

	if cfg.Heartbeat != nil {
		extra = append(extra, state.WithHeartbeatConfig(*cfg.Heartbeat))
	}
	if cfg.HeaderTimes != nil {
		extra = append(extra, state.WithHeaderTimes(cfg.HeaderTimes))
	}
	extra = append(extra, state.WithStampWallClock(time.Now))
	return extra
}

func httpSessionOpts(cfg HTTPSessionConfig, extra ...SessionOption) []SessionOption {
	if src := cfg.warmKeySource(); src != nil {
		extra = append(extra, WithWarmKeyGrantSource(src))
	}
	if cfg.Heartbeat != nil {
		extra = append(extra, WithHeartbeatConfig(*cfg.Heartbeat))
	}
	if cfg.RequireHeightSeed {
		extra = append(extra, WithRequireHeightSeed(true))
	}
	if cfg.DisableHeightSyncHeartbeat {
		extra = append(extra, WithDisableHeightSyncHeartbeat(true))
	}
	if cfg.QuietSettleDelay > 0 {
		extra = append(extra, WithQuietSettleDelay(cfg.QuietSettleDelay))
	}
	if cfg.StepTimer != nil {
		extra = append(extra, WithStepTimer(cfg.StepTimer))
	}
	return extra
}

// warmKeySource is the configured grant source, or the bridge when it is one.
func (cfg HTTPSessionConfig) warmKeySource() bridge.WarmKeyGrantSource {
	if cfg.WarmKeys != nil {
		return cfg.WarmKeys
	}
	if src, ok := cfg.Bridge.(bridge.WarmKeyGrantSource); ok {
		return src
	}
	return nil
}
