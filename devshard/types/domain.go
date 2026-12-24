package types

import (
	"fmt"
	"strconv"
	"strings"
)

// DevshardStateRootAndProtocolVersion is the default protocol name when no
// link-time stamp is set (plain `go test` / local builds). Release binaries set
// the protocol name via `make devshardd-build DEVSHARD_VERSION=<name>` — same
// as approved_versions.name. See devshard/docs/upgrade.md.
const DevshardStateRootAndProtocolVersion = "v7"

// DefaultStateRootVersion is the tag used when no explicit bind version is provided.
const DefaultStateRootVersion = DevshardStateRootAndProtocolVersion

func EnforcesPromptShape(version string) bool {
	version = strings.TrimSpace(version)
	if len(version) != 0 && (version[0] == 'v' || version[0] == 'V') {
		version = version[1:]
	}
	suffix := strings.TrimLeft(version, "0123456789")
	number, err := strconv.Atoi(version[:len(version)-len(suffix)])
	return err == nil && number >= 7
}

// NormalizeVersion returns the state-root / settlement protocol tag, defaulting when empty.
func NormalizeVersion(version string) string {
	if strings.TrimSpace(version) == "" {
		return DefaultStateRootVersion
	}
	return version
}

// StartRequiresFloorProtocolVersion is the first state-root tag on which an
// empty floor rejects MsgStartInference. A session stored under an earlier
// tag still replays an empty first start. Tags that are not vN keep that
// earlier rule.
const StartRequiresFloorProtocolVersion = "v7"

// StampRequiresTimeProtocolVersion is the first state-root tag on which a
// stamped message (observed_height > 0) must carry observed_time_ms > 0.
// Earlier tags still accept 0. Tags that are not vN keep the earlier rule.
// Same floor as StartRequiresFloor: v7 ships both rules; no separate v8 bump.
const StampRequiresTimeProtocolVersion = "v7"

// StartRequiresFloor reports whether a session at version rejects a start
// while F is empty. v7 and later do. v6 and non-numeric tags do not.
func StartRequiresFloor(version string) bool {
	n, ok := stateRootVersionOrdinal(version)
	floor, fok := stateRootVersionOrdinal(StartRequiresFloorProtocolVersion)
	return ok && fok && n >= floor
}

// StampRequiresTime reports whether a session at version rejects a stamped
// message with observed_time_ms <= 0. v7 and later do. v6 and non-numeric
// tags do not.
func StampRequiresTime(version string) bool {
	n, ok := stateRootVersionOrdinal(version)
	floor, fok := stateRootVersionOrdinal(StampRequiresTimeProtocolVersion)
	return ok && fok && n >= floor
}

// UsageChallengeProtocolVersion is the first state-root tag on which
// MsgUsageChallenge applies. Hosts of an earlier tag do not know the
// transaction, so opening one there would split the session.
const UsageChallengeProtocolVersion = "v7"

// SupportsUsageChallenge reports whether a session at version accepts
// MsgUsageChallenge. v7 and later do. v6 and non-numeric tags do not.
func SupportsUsageChallenge(version string) bool {
	n, ok := stateRootVersionOrdinal(version)
	floor, fok := stateRootVersionOrdinal(UsageChallengeProtocolVersion)
	return ok && fok && n >= floor
}

func stateRootVersionOrdinal(version string) (int, bool) {
	version = strings.TrimSpace(version)
	if len(version) < 2 || (version[0] != 'v' && version[0] != 'V') {
		return 0, false
	}
	n, err := strconv.Atoi(version[1:])
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// SessionPhase represents the phase of a devshard session.
type SessionPhase uint8

const (
	PhaseActive     SessionPhase = 0
	PhaseFinalizing SessionPhase = 1
	PhaseSettlement SessionPhase = 2
)

// InferenceStatus represents the lifecycle state of an inference.
type InferenceStatus uint8

const (
	StatusPending InferenceStatus = iota
	StatusStarted
	StatusFinished
	StatusChallenged
	StatusValidated
	StatusInvalidated
	StatusTimedOut
)

// InferenceRecord tracks the state of a single inference within a session.
type InferenceRecord struct {
	Status             InferenceStatus `json:"status"`
	ExecutorSlot       uint32          `json:"executor_slot"`
	Model              string          `json:"model"`
	PromptHash         []byte          `json:"prompt_hash"`
	ResponseHash       []byte          `json:"response_hash,omitempty"`
	ServedHash         []byte          `json:"served_hash,omitempty"`
	InputLength        uint64          `json:"input_length"`
	MaxTokens          uint64          `json:"max_tokens"`
	InputTokens        uint64          `json:"input_tokens,omitempty"`
	OutputTokens       uint64          `json:"output_tokens,omitempty"`
	ReservedCost       uint64          `json:"reserved_cost"`
	ActualCost         uint64          `json:"actual_cost,omitempty"`
	StartedAt          int64           `json:"started_at,omitempty"`
	ConfirmedAt        int64           `json:"confirmed_at,omitempty"`
	StartedAtHeight    uint64          `json:"started_at_height,omitempty"`
	StartedAtBlockHash []byte          `json:"started_at_block_hash,omitempty"`
	ConfirmedAtHeight  uint64          `json:"confirmed_at_height,omitempty"`
	// ConfirmedAtBlockHash is the confirm stamp's observed_block_hash when the
	// confirm carried one. Empty for legacy / unstamped confirms. Bound into
	// the state root like StartedAtBlockHash.
	ConfirmedAtBlockHash []byte `json:"confirmed_at_block_hash,omitempty"`
	// StartedAtTimeMs / ConfirmedAtTimeMs hold carried stamp times
	// (MsgStartInference / MsgConfirmStart observed_time_ms) when non-zero.
	// Omitted from the state-root hash: seal/drain read them from the live
	// record / floor; the root still commits to stamp heights and hashes only.
	StartedAtTimeMs   int64     `json:"started_at_time_ms,omitempty"`
	ConfirmedAtTimeMs int64     `json:"confirmed_at_time_ms,omitempty"`
	VotesValid        uint32    `json:"votes_valid,omitempty"`
	VotesInvalid      uint32    `json:"votes_invalid,omitempty"`
	ValidatedBy       Bitmap128 `json:"validated_by,omitempty"`

	UsageChallenged                 bool                  `json:"usage_challenged,omitempty"`
	UsageChallengeReason            UsageChallengeReason  `json:"usage_challenge_reason,omitempty"`
	UsageChallengeOpenedAtNonce     uint64                `json:"usage_challenge_opened_at_nonce,omitempty"`
	UsageChallengeOpenedAtMs        int64                 `json:"usage_challenge_opened_at_ms,omitempty"`
	UsageChallengeQueue             []string              `json:"usage_challenge_queue,omitempty"`
	UsageChallengeYields            []UsageChallengeYield `json:"usage_challenge_yields,omitempty"`
	UsageChallengeGroupAdmittedAtMs int64                 `json:"usage_challenge_group_admitted_at_ms,omitempty"`
	UsageChallengeClosure           UsageChallengeClosure `json:"usage_challenge_closure,omitempty"`
}

// UsageChallengeYield records the turn time and a signed reason, an RPC failure or both.
type UsageChallengeYield struct {
	Address     string                           `json:"address"`
	RPCCode     UsageChallengeRPCCode            `json:"rpc_code,omitempty"`
	Reason      UsageChallengeInconclusiveReason `json:"reason,omitempty"`
	FloorTimeMs int64                            `json:"floor_time_ms"`
}

// HostStats tracks per-host performance metrics within a session.
type HostStats struct {
	// Assigned counts accepted StartInference messages routed to this slot.
	// It is cumulative across sealing and is populated by v7+ protocols only.
	Assigned             uint64
	Missed               uint32
	Invalid              uint32
	Cost                 uint64
	RequiredValidations  uint32
	CompletedValidations uint32
	Validated            uint32
	Finished             uint32
}

// ProtocolVersion identifies the gateway/runtime protocol version for
// compatibility of rotation-created escrows and related registry stamps.
type ProtocolVersion string

const (
	ProtocolV1             ProtocolVersion = "1"
	ProtocolV2             ProtocolVersion = "2"
	ProtocolV3             ProtocolVersion = "3"
	ProtocolV4             ProtocolVersion = "4"
	ProtocolV41            ProtocolVersion = "4.1"
	ProtocolV5             ProtocolVersion = "5"
	ProtocolV6             ProtocolVersion = "6"
	DefaultProtocolVersion                 = ProtocolV6
)

// SessionConfig holds session-level parameters.
type SessionConfig struct {
	RefusalTimeout    int64  // seconds before reason=refused timeout
	ExecutionTimeout  int64  // seconds before reason=execution timeout
	TokenPrice        uint64 // price per input / output token (flat per session)
	CreateDevshardFee uint64 // one-time fee charged when creating a devshard session
	FeePerNonce       uint64 // fee charged per applied nonce (diff)
	// VoteThreshold is frozen in state.Config at session creation (from escrow lane A).
	// Consensus logic must read it only via state.StateMachine (applyValidationVote,
	// applyTimeout); external packages use StateMachine.VoteThreshold() for display.
	VoteThreshold            uint32
	ValidationRate           uint32 // basis points (10000 = 100%, 1000 = 10%)
	InferenceSealGraceNonces uint32
	// InferenceSealGraceSeconds is extra state-clock time after ExecutionTimeout
	// before a still-Finished inference may auto-seal.
	InferenceSealGraceSeconds uint32
	AutoSealEveryNNonces      uint32
	// HeightsyncTimeoutClock selects the active timeout clock for this session.
	// False (default / missing on-chain field) = legacy wall started_at /
	// confirmed_at. True = stamp / header-time. Frozen from the escrow at bind.
	HeightsyncTimeoutClock bool
	// ChatFrameJoin is how many content tokens share one gzip chunk after the
	// first chunk. Frozen from the escrow at bind.
	ChatFrameJoin uint32
	// ChatFrameSignEvery is how many content tokens share one signature.
	// Frozen from the escrow at bind. The integer is a token count, not a
	// chunk count. A stored value below MinChatFrameSignEvery is raised to
	// it when the schedule is applied.
	ChatFrameSignEvery uint32
}

// EscrowState is the full state of a devshard session.
type EscrowState struct {
	EscrowID string
	// StateRootAndProtocolVersion is the protocol tag stamped at session creation
	// (WithStateRootAndProtocolVersion) and copied into settlement payloads. It
	// matches CreateSessionParams.Version / host boundVersion (approved_versions.name).
	StateRootAndProtocolVersion string
	Config                      SessionConfig
	Group                       []SlotAssignment
	Balance                     uint64
	Fees                        uint64 // total fees collected (devshard create + per-nonce)
	Phase                       SessionPhase
	FinalizeNonce               uint64
	Inferences                  map[uint64]*InferenceRecord
	HostStats                   map[uint32]*HostStats
	WarmKeys                    map[uint32]string // slot ID -> warm key address, lazily populated
	LatestNonce                 uint64
	LastDiffRoot                []byte `json:"last_diff_root,omitempty"`

	// Height-sync forced turn + cadence swallow (hashed into state root).
	HeightSyncForcedStart         uint64
	HeightSyncForcedEnd           uint64 // inclusive; cleared once LatestNonce > ForcedEnd
	HeightSyncCadenceSwallowUntil uint64 // suppress periodic Anchor on (SwallowFe, SwallowUntil]
	HeightSyncSwallowFe           uint64
	HeightSyncTurnK               uint64 // snapshot K from opening MsgForceHeightSyncTurn
	HeightSyncTurnSlots           uint64
	HeightSyncTurnReason          string
	// HeightSyncLastCompletedHeight is h_last (complete turns only). Derived from
	// Diff replay; not hashed into the state root (tracker is reconstructible).
	HeightSyncLastCompletedHeight uint64
	HeightSyncLatestTurnStart     uint64

	// SealedAcc is the Phase 1 incremental accumulator over sealed inference
	// commitments (32 bytes). Updated on each SealInference and settlement drain.
	SealedAcc []byte `json:"sealed_acc,omitempty"`
}

// HeightSyncEscrowCommit is the subset of EscrowState hashed into the state root.
type HeightSyncEscrowCommit struct {
	ForcedStart, ForcedEnd         uint64
	CadenceSwallowUntil, SwallowFe uint64
	TurnK, TurnSlots               uint64
	Reason                         string
}

// HeightSyncEscrowCommitFromState extracts height-sync fields for state hashing.
func HeightSyncEscrowCommitFromState(s *EscrowState) HeightSyncEscrowCommit {
	if s == nil {
		return HeightSyncEscrowCommit{}
	}
	return HeightSyncEscrowCommit{
		ForcedStart:         s.HeightSyncForcedStart,
		ForcedEnd:           s.HeightSyncForcedEnd,
		CadenceSwallowUntil: s.HeightSyncCadenceSwallowUntil,
		SwallowFe:           s.HeightSyncSwallowFe,
		TurnK:               s.HeightSyncTurnK,
		TurnSlots:           s.HeightSyncTurnSlots,
		Reason:              s.HeightSyncTurnReason,
	}
}

// Diff is the protocol primitive: what the user creates and signs.
// UserSig covers hash(proto_serialize(Nonce, Txs)).
// Txs uses the proto-generated DevshardTx with its oneof discriminator,
// which structurally guarantees exactly one tx type per entry.
type Diff struct {
	Nonce         uint64
	Txs           []*DevshardTx
	UserSig       []byte
	PostStateRoot []byte
}

// HeaderTimeRow is a legacy journal row (height, hash, time). Deprecated: kept
// only so old diffs.header_times_json can decode; apply never seeds from it.
type HeaderTimeRow struct {
	Height uint64 `json:"height"`
	Hash   []byte `json:"hash,omitempty"`
	TimeMs int64  `json:"time_ms"`
}

// DiffRecord is the storage representation: Diff + computed metadata.
type DiffRecord struct {
	Diff
	StateHash    []byte
	Signatures   map[uint32][]byte
	WarmKeyDelta map[uint32]string // warm key bindings introduced at this nonce
	CreatedAt    int64
	// Deprecated: legacy local-journal snapshot. Decode-only for old rows;
	// storage never writes these; apply ignores them. Not covered by UserSig.
	HeaderTimes      []HeaderTimeRow
	HeaderTimesKnown bool
}

// ComputeWarmKeyDelta returns entries in after that are not in before.
func ComputeWarmKeyDelta(before, after map[uint32]string) map[uint32]string {
	if len(after) == 0 {
		return nil
	}
	var delta map[uint32]string
	for slotID, addr := range after {
		if before[slotID] != addr {
			if delta == nil {
				delta = make(map[uint32]string)
			}
			delta[slotID] = addr
		}
	}
	return delta
}

// SlotAssignment maps a slot to a validator in the session group.
// SlotIDs must be compact indices 0..len(group)-1 (required by Bitmap128).
type SlotAssignment struct {
	SlotID           uint32
	ValidatorAddress string
}

// ValidateGroup checks that group[i].SlotID == i for all entries, group size
// is within bounds, and the group is non-empty. This ordering invariant is
// required by direct indexing in transport and user code: group[slotID].
func ValidateGroup(group []SlotAssignment) error {
	n := len(group)
	if n == 0 {
		return fmt.Errorf("%w: empty", ErrInvalidGroup)
	}
	if n > MaxGroupSize {
		return fmt.Errorf("%w: %d slots exceeds max %d", ErrInvalidGroup, n, MaxGroupSize)
	}
	for i, s := range group {
		if s.SlotID != uint32(i) {
			return fmt.Errorf("%w: group[%d].SlotID = %d, want %d", ErrInvalidGroup, i, s.SlotID, i)
		}
	}
	return nil
}
