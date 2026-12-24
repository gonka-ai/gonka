package nodemanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"common/chainoracle/blocks"
	"common/chainoracle/blocks/nmrpc"
	"common/nodemanager/gen"
	commonobs "common/observability"
	"common/runtimeconfig"
	"decentralized-api/apiconfig"
	"decentralized-api/broker"
	"decentralized-api/chainphase"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"log/slog"
)

// brokerAcquirer is the subset of broker.Broker used by this server.
// broker.Broker satisfies this interface directly.
type brokerAcquirer interface {
	AcquireMLNode(ctx context.Context, model string, skipNodeIDs []string, sessionKey string, prefixHashes []uint64) (lockID, endpoint, nodeID string, err error)
	ReleaseMLNode(lockID string, outcome broker.InferenceResult) (nodeID string, err error)
	TriggerStatusQuery(bypassDebounce bool)
	GetNodes() ([]broker.NodeResponse, error)
}

// Server implements gen.NodeManagerServer.
type Server struct {
	gen.UnimplementedNodeManagerServer
	broker        brokerAcquirer
	configManager *apiconfig.ConfigManager
	phaseTracker  *chainphase.ChainPhaseTracker
	runtimeConfig *runtimeconfig.Server
	hostEvents    *apiconfig.HostEventRing
	hostLog       HostEventLog
	hostStatus    HostEventStatus
	escrowLoad    *broker.EscrowLoadTracker
	blockOracle   blocks.BlockOracle
}

// HostEventLog is the durable catch-up window behind the ring.
// Reads do not take the writer lock.
type HostEventLog interface {
	Read(ctx context.Context, afterSeq uint64, kinds []apiconfig.HostEventKind, limit int) (rows []apiconfig.HostEvent, generation uint64, err error)
	ResolveBlock(ctx context.Context, height int64) (seq uint64, found bool, generation uint64, err error)
	Oldest(ctx context.Context) (seq uint64, empty bool, generation uint64, err error)
	// FeedHead is the last committed sequence and the store generation.
	// empty is true when this writer has no rows; seq is then 0.
	// GetHostEvents uses it while the ring has not been restored.
	FeedHead(ctx context.Context) (seq, generation uint64, empty bool, err error)
}

// HostEventStatus is the feed cursor. EmittedHeight 0 means nothing has been committed.
// TipHeight is the node height. Stalled is the feed's stall flag.
// RingRestored is false while boot has not loaded the ring from the store.
type HostEventStatus interface {
	Stalled() bool
	EmittedHeight() int64
	TipHeight() int64
	RingRestored() bool
}

// ServerOption configures optional Server dependencies.
type ServerOption func(*Server)

// WithHostEventRing enables GetHostEvents. Without it the RPC returns FailedPrecondition.
func WithHostEventRing(ring *apiconfig.HostEventRing) ServerOption {
	return func(s *Server) { s.hostEvents = ring }
}

// WithHostEventLog reads catch-up pages from the store when the cursor is older than the ring.
func WithHostEventLog(log HostEventLog) ServerOption {
	return func(s *Server) { s.hostLog = log }
}

// WithHostEventStatus supplies emitted height, chain tip, and the stall flag.
func WithHostEventStatus(st HostEventStatus) ServerOption {
	return func(s *Server) { s.hostStatus = st }
}

// WithEscrowLoadTracker attaches the per-escrow acquire rate tracker used to
// populate GetHostEventsResponse.escrow_load.
func WithEscrowLoadTracker(t *broker.EscrowLoadTracker) ServerOption {
	return func(s *Server) { s.escrowLoad = t }
}

// WithBlockOracle serves GetBlockHeader / ProveBlockPath from the same
// BlockOracle as HTTP GET /block/:height. Nil (omitted) → FailedPrecondition.
func WithBlockOracle(o blocks.BlockOracle) ServerOption {
	return func(s *Server) { s.blockOracle = o }
}

// NewServer creates a NodeManager gRPC server. configManager and phaseTracker are
// required for GetRuntimeConfig; either may be nil to disable that RPC.
// Pass WithHostEventRing to enable GetHostEvents (nil / omitted → FailedPrecondition).
func NewServer(b brokerAcquirer, configManager *apiconfig.ConfigManager, phaseTracker *chainphase.ChainPhaseTracker, opts ...ServerOption) *Server {
	s := &Server{
		broker:        b,
		configManager: configManager,
		phaseTracker:  phaseTracker,
	}
	if configManager != nil {
		s.runtimeConfig = newRuntimeConfigServer(configManager, phaseTracker)
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// validSessionKey reports whether key is exactly 64 lowercase hex characters, the digest a gateway sends.
// It must match the mlnode proxy's _SESSION_KEY_RE.
func validSessionKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if c := key[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (s *Server) AcquireMLNode(ctx context.Context, req *gen.AcquireMLNodeRequest) (*gen.AcquireMLNodeResponse, error) {
	sessionKey := req.GetSessionKey()
	if !validSessionKey(sessionKey) {
		sessionKey = ""
	}
	lockID, endpoint, nodeID, err := s.broker.AcquireMLNode(ctx, req.Model, req.ExcludedNodes, sessionKey, req.GetPrefixBlockHashes())
	if err == nil {
		if s.escrowLoad != nil {
			s.escrowLoad.Record(req.GetEscrowId())
		}
		logMLNodeStage(ctx, slog.LevelInfo, StageMLNodeAcquire,
			"outcome", "acquired",
			"node_id", nodeID,
			"lock_id", lockID,
			"endpoint", endpoint,
			"model", req.GetModel(),
			"escrow_id", req.GetEscrowId(),
			"excluded", strings.Join(req.GetExcludedNodes(), ","),
		)
		return &gen.AcquireMLNodeResponse{LockId: lockID, Endpoint: endpoint, NodeId: nodeID}, nil
	}
	if errors.Is(err, broker.ErrNoNodesAvailable) {
		logMLNodeStage(ctx, slog.LevelError, StageMLNodeAcquire,
			"outcome", "no_nodes_available",
			"model", req.GetModel(),
			"escrow_id", req.GetEscrowId(),
			"excluded", strings.Join(req.GetExcludedNodes(), ","),
		)
		return nil, status.Error(codes.ResourceExhausted, "no nodes available")
	}
	if ctx.Err() != nil {
		logMLNodeStage(ctx, slog.LevelError, StageMLNodeAcquire,
			"outcome", "context_error",
			"model", req.GetModel(),
			"escrow_id", req.GetEscrowId(),
			"error", ctx.Err().Error(),
		)
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	// queue is full, so returning unavailable code
	logMLNodeStage(ctx, slog.LevelError, StageMLNodeAcquire,
		"outcome", "unavailable",
		"model", req.GetModel(),
		"escrow_id", req.GetEscrowId(),
		"error", err.Error(),
	)
	return nil, status.Error(codes.Unavailable, err.Error())
}

func (s *Server) ReleaseMLNode(ctx context.Context, req *gen.ReleaseMLNodeRequest) (*gen.ReleaseMLNodeResponse, error) {
	lockID := req.GetLockId()
	outcome := outcomeFromProto(req.Outcome)
	nodeID, err := s.broker.ReleaseMLNode(lockID, outcome)
	if err == nil {
		if req.Outcome == gen.ReleaseOutcome_TRANSPORT_ERROR || req.Outcome == gen.ReleaseOutcome_TIMEOUT {
			s.broker.TriggerStatusQuery(false)
		}
		logMLNodeStage(ctx, slog.LevelInfo, StageMLNodeRelease,
			"lock_id", lockID,
			"node_id", nodeID,
			"outcome", req.GetOutcome().String(),
			"released", true,
		)
		return &gen.ReleaseMLNodeResponse{}, nil
	}
	if errors.Is(err, broker.ErrLockNotFound) {
		logMLNodeStage(ctx, slog.LevelError, StageMLNodeRelease,
			"lock_id", lockID,
			"node_id", "",
			"outcome", req.GetOutcome().String(),
			"released", false,
		)
		return nil, status.Error(codes.NotFound, broker.ErrLockNotFound.Error())
	}
	logMLNodeStage(ctx, slog.LevelError, StageMLNodeRelease,
		"lock_id", lockID,
		"node_id", nodeID,
		"outcome", req.GetOutcome().String(),
		"released", false,
		"error", err.Error(),
	)
	return nil, status.Error(codes.Internal, err.Error())
}

// logMLNodeStage emits the node-selection line. Failures stay at Error and
// keep subsystem=Nodes, the field the previous logging.Error calls carried.
func logMLNodeStage(ctx context.Context, level slog.Level, stage string, kv ...any) {
	args := make([]any, 0, 2+len(kv))
	if level >= slog.LevelError {
		args = append(args, "subsystem", "Nodes")
	}
	args = append(args, kv...)
	commonobs.StageLevel(ctx, level, stage, args...)
}

func (s *Server) ListNodeCapacity(_ context.Context, _ *gen.ListNodeCapacityRequest) (*gen.ListNodeCapacityResponse, error) {
	if s.broker == nil {
		return nil, status.Error(codes.FailedPrecondition, "node capacity: broker not configured")
	}
	nodes, err := s.broker.GetNodes()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "node capacity: get nodes: %v", err)
	}
	out := &gen.ListNodeCapacityResponse{
		ServedAtUnix: time.Now().Unix(),
	}
	for _, nr := range nodes {
		statusStr := nr.State.CurrentStatus.String()
		maxConcurrent := int32(nr.Node.MaxConcurrent)
		lockCount := int32(nr.State.LockCount)
		if len(nr.Node.Models) == 0 {
			out.Nodes = append(out.Nodes, &gen.NodeCapacityEntry{
				NodeId:        nr.Node.Id,
				MaxConcurrent: maxConcurrent,
				LockCount:     lockCount,
				Status:        statusStr,
			})
			continue
		}
		for model := range nr.Node.Models {
			out.Nodes = append(out.Nodes, &gen.NodeCapacityEntry{
				NodeId:        nr.Node.Id,
				Model:         model,
				MaxConcurrent: maxConcurrent,
				LockCount:     lockCount,
				Status:        statusStr,
			})
		}
	}
	return out, nil
}

func (s *Server) GetRuntimeConfig(ctx context.Context, req *gen.GetRuntimeConfigRequest) (*gen.GetRuntimeConfigResponse, error) {
	if s.configManager == nil || s.runtimeConfig == nil {
		return nil, status.Error(codes.FailedPrecondition, "runtime config: config manager not configured")
	}
	return s.runtimeConfig.Handle(ctx, req)
}

func (s *Server) GetBlockHeader(ctx context.Context, req *gen.GetBlockHeaderRequest) (*gen.GetBlockHeaderResponse, error) {
	return nmrpc.GetBlockHeader(ctx, s.blockOracle, req)
}

func (s *Server) ProveBlockPath(ctx context.Context, req *gen.ProveBlockPathRequest) (*gen.ProveBlockPathResponse, error) {
	return nmrpc.ProveBlockPath(ctx, s.blockOracle, req)
}

func currentEpochID(pt *chainphase.ChainPhaseTracker) uint64 {
	if pt == nil {
		return 0
	}
	es := pt.GetCurrentEpochState()
	if es == nil {
		return 0
	}
	return es.LatestEpoch.EpochIndex
}

func outcomeFromProto(o gen.ReleaseOutcome) broker.InferenceResult {
	switch o {
	case gen.ReleaseOutcome_SUCCESS:
		return broker.InferenceSuccess{}
	case gen.ReleaseOutcome_TRANSPORT_ERROR:
		return broker.InferenceError{Message: "transport error"}
	case gen.ReleaseOutcome_APPLICATION_ERROR:
		return broker.InferenceError{Message: "application error"}
	case gen.ReleaseOutcome_TIMEOUT:
		return broker.InferenceError{Message: "timeout"}
	default:
		return broker.InferenceError{Message: fmt.Sprintf("unknown outcome: %v", o)}
	}
}
