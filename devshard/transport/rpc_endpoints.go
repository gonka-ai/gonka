package transport

import (
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"devshard/logging"
)

const (
	EndpointChat             = "chat"
	EndpointGossip           = "gossip"
	EndpointDiffs            = "diffs"
	EndpointSignatures       = "signatures"
	EndpointMempool          = "mempool"
	EndpointState            = "state"
	EndpointSeed             = "height-sync"
	EndpointRepair           = "repair"
	EndpointVerifyTimeout    = "verify-timeout"
	EndpointVerifyErrorMiss  = "verify-error-miss"
	EndpointChallengeReceipt = "challenge-receipt"
	EndpointPayload          = "payload"
)

// See devshard/docs/peer-connections.md, "Connection health and limits".
const DefaultRPCMaxConnsPerPeer = int(DefaultRPCMaxStreams)

const DefaultRPCMaxIdleConnsPerPeer = 128

const HostRPCEscrowID = "_"

const (
	envRPCEndpoints       = "DEVSHARD_RPC_ENDPOINTS"
	envRPCMaxConnsPerPeer = "DEVSHARD_RPC_MAX_CONNS_PER_PEER"
)

type EndpointSet map[string]struct{}

func (s EndpointSet) Empty() bool {
	return len(s) == 0
}

func (s EndpointSet) Has(name string) bool {
	if len(s) == 0 {
		return false
	}
	_, ok := s[name]
	return ok
}

var attachRPCEndpoints = []string{
	EndpointChat,
	EndpointSignatures,
	EndpointMempool,
	EndpointState,
	EndpointDiffs,
	EndpointGossip,
	EndpointRepair,
	EndpointSeed,
	EndpointVerifyTimeout,
	EndpointVerifyErrorMiss,
	EndpointChallengeReceipt,
	EndpointPayload,
}

var knownRPCEndpoints = map[string]struct{}{
	EndpointChat:             {},
	EndpointGossip:           {},
	EndpointDiffs:            {},
	EndpointSignatures:       {},
	EndpointMempool:          {},
	EndpointState:            {},
	EndpointSeed:             {},
	EndpointRepair:           {},
	EndpointVerifyTimeout:    {},
	EndpointVerifyErrorMiss:  {},
	EndpointChallengeReceipt: {},
	EndpointPayload:          {},
}

var unwiredRPCWarnOnce sync.Once

func (s EndpointSet) NeedsAttach() bool {
	for _, name := range attachRPCEndpoints {
		if s.Has(name) {
			return true
		}
	}
	return false
}

func ParseRPCEndpoints(raw string) EndpointSet {
	set := EndpointSet{}
	for _, part := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		set[name] = struct{}{}
	}
	return set
}

func AllRPCEndpoints() EndpointSet {
	set := make(EndpointSet, len(attachRPCEndpoints))
	for _, name := range attachRPCEndpoints {
		set[name] = struct{}{}
	}
	return set
}

var (
	endpointsIgnoredOnce sync.Once
	partialRPCWarnOnce   sync.Once
)

func ResolveRPCEndpoints(set EndpointSet) EndpointSet {
	if set.Empty() || endpointSetCoversAttach(set) {
		if set.Empty() {
			return AllRPCEndpoints()
		}
		return set
	}
	partialRPCWarnOnce.Do(func() {
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		logging.Warn("peer RPC endpoint list is incomplete; every Connect method is used",
			"subsystem", "transport",
			"configured", strings.Join(names, ","),
		)
	})
	return AllRPCEndpoints()
}

func endpointSetCoversAttach(set EndpointSet) bool {
	if len(set) != len(attachRPCEndpoints) {
		return false
	}
	for _, name := range attachRPCEndpoints {
		if !set.Has(name) {
			return false
		}
	}
	return true
}

func RPCEndpointsFromEnv() EndpointSet {
	raw := strings.TrimSpace(os.Getenv(envRPCEndpoints))
	if raw != "" {
		endpointsIgnoredOnce.Do(func() {
			logging.Warn("DEVSHARD_RPC_ENDPOINTS is ignored; every peer method uses Connect",
				"subsystem", "transport",
				"value", raw,
			)
		})
	}
	return AllRPCEndpoints()
}

func isAttachRPCEndpoint(name string) bool {
	for _, n := range attachRPCEndpoints {
		if n == name {
			return true
		}
	}
	return false
}

func classifyUnwiredRPCEndpoints(s EndpointSet) (unwired, unknown []string) {
	for name := range s {
		if isAttachRPCEndpoint(name) {
			continue
		}
		if _, ok := knownRPCEndpoints[name]; ok {
			unwired = append(unwired, name)
		} else {
			unknown = append(unknown, name)
		}
	}
	sort.Strings(unwired)
	sort.Strings(unknown)
	return unwired, unknown
}

func warnUnwiredRPCEndpoints(s EndpointSet) {
	unwired, unknown := classifyUnwiredRPCEndpoints(s)
	if len(unwired) == 0 && len(unknown) == 0 {
		return
	}
	unwiredRPCWarnOnce.Do(func() {
		logging.Warn("DEVSHARD_RPC_ENDPOINTS names are not served over Connect; those methods stay HTTP",
			"subsystem", "transport",
			"unwired", strings.Join(unwired, ","),
			"unknown", strings.Join(unknown, ","),
			"wired", strings.Join(attachRPCEndpoints, ","),
		)
	})
}

func RPCMaxConnsPerPeerFromEnv() int {
	raw := strings.TrimSpace(os.Getenv(envRPCMaxConnsPerPeer))
	if raw == "" {
		return DefaultRPCMaxConnsPerPeer
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return DefaultRPCMaxConnsPerPeer
	}
	return n
}

// See devshard/docs/peer-connections.md, "Which calls go over Connect".
func SelectTransport(httpClient *HTTPClient, hostAddress string, endpoints EndpointSet, extra *ClientConfig) any {
	warnUnwiredRPCEndpoints(endpoints)
	if httpClient == nil || !endpoints.NeedsAttach() {
		return httpClient
	}
	hostAddress = strings.TrimSpace(hostAddress)
	if hostAddress == "" {
		return httpClient
	}
	cfg := peerConnConfigFromClient(httpClient, hostAddress, extra)
	conn := acquirePeerConn(cfg)
	return NewRPCClient(httpClient, conn, endpoints)
}

func peerConnConfigFromClient(httpClient *HTTPClient, hostAddress string, extra *ClientConfig) PeerConnConfig {
	maxConns := RPCMaxConnsPerPeerFromEnv()
	var adoption *PeerRPCAdoption
	chatCompressMinBytes := 0
	if extra != nil {
		chatCompressMinBytes = extra.ChatCompressMinBytes
		if extra.RPCMaxConnsPerPeer > 0 {
			maxConns = extra.RPCMaxConnsPerPeer
		}
		adoption = extra.RPCAdoption
	}
	base := httpClient.BaseURL()
	dial, err := PeerRPCDialSetFromEnv(base)
	if err != nil {
		logging.Warn("peer rpc dial set; HTTP/1.1 on InferenceUrl",
			"subsystem", "transport",
			"error", err,
		)
		dial = PeerRPCDialSet{InferenceURL: base}
	}
	grpc := RPCH2GRPCEnabled(os.Getenv(envRPCH2GRPC)) && dial.H2URL != ""
	return PeerConnConfig{
		BaseURL:              base,
		RoutePrefix:          httpClient.RoutePrefix(),
		DoorEscrowID:         httpClient.escrowID,
		HostAddress:          strings.TrimSpace(hostAddress),
		Signer:               httpClient.signer,
		MaxConns:             maxConns,
		Adoption:             adoption,
		DialSet:              dial,
		GRPC:                 grpc,
		ChatCompressMinBytes: chatCompressMinBytes,
	}
}
