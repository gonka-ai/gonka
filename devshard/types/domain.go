package types

import (
	"fmt"
	"strconv"
	"strings"
)

const DevshardStateRootAndProtocolVersion = "v7"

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

func NormalizeVersion(version string) string {
	if strings.TrimSpace(version) == "" {
		return DefaultStateRootVersion
	}
	return version
}

// See README.md, "Protocol version".
const StartRequiresFloorProtocolVersion = "v7"

const StampRequiresTimeProtocolVersion = "v7"

func StartRequiresFloor(version string) bool {
	n, ok := stateRootVersionOrdinal(version)
	floor, fok := stateRootVersionOrdinal(StartRequiresFloorProtocolVersion)
	return ok && fok && n >= floor
}

func StampRequiresTime(version string) bool {
	n, ok := stateRootVersionOrdinal(version)
	floor, fok := stateRootVersionOrdinal(StampRequiresTimeProtocolVersion)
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

type SessionPhase uint8

const (
	PhaseActive     SessionPhase = 0
	PhaseFinalizing SessionPhase = 1
	PhaseSettlement SessionPhase = 2
)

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

type InferenceRecord struct {
	Status               InferenceStatus `json:"status"`
	ExecutorSlot         uint32          `json:"executor_slot"`
	Model                string          `json:"model"`
	PromptHash           []byte          `json:"prompt_hash"`
	ResponseHash         []byte          `json:"response_hash,omitempty"`
	ServedHash           []byte          `json:"served_hash,omitempty"`
	InputLength          uint64          `json:"input_length"`
	MaxTokens            uint64          `json:"max_tokens"`
	InputTokens          uint64          `json:"input_tokens,omitempty"`
	OutputTokens         uint64          `json:"output_tokens,omitempty"`
	ReservedCost         uint64          `json:"reserved_cost"`
	ActualCost           uint64          `json:"actual_cost,omitempty"`
	StartedAt            int64           `json:"started_at,omitempty"`
	ConfirmedAt          int64           `json:"confirmed_at,omitempty"`
	StartedAtHeight      uint64          `json:"started_at_height,omitempty"`
	StartedAtBlockHash   []byte          `json:"started_at_block_hash,omitempty"`
	ConfirmedAtHeight    uint64          `json:"confirmed_at_height,omitempty"`
	ConfirmedAtBlockHash []byte          `json:"confirmed_at_block_hash,omitempty"`
	StartedAtTimeMs      int64           `json:"started_at_time_ms,omitempty"`
	ConfirmedAtTimeMs    int64           `json:"confirmed_at_time_ms,omitempty"`
	VotesValid           uint32          `json:"votes_valid,omitempty"`
	VotesInvalid         uint32          `json:"votes_invalid,omitempty"`
	ValidatedBy          Bitmap128       `json:"validated_by,omitempty"`
}

type HostStats struct {
	Assigned             uint64
	Missed               uint32
	Invalid              uint32
	Cost                 uint64
	RequiredValidations  uint32
	CompletedValidations uint32
	Validated            uint32
	Finished             uint32
}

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

type SessionConfig struct {
	RefusalTimeout            int64
	ExecutionTimeout          int64
	TokenPrice                uint64
	CreateDevshardFee         uint64
	FeePerNonce               uint64
	VoteThreshold             uint32
	ValidationRate            uint32
	InferenceSealGraceNonces  uint32
	InferenceSealGraceSeconds uint32
	AutoSealEveryNNonces      uint32
	HeightsyncTimeoutClock    bool
	ChatFrameJoin             uint32
	ChatFrameSignEvery        uint32
}

// See README.md, "Escrow state and snapshots".
type EscrowState struct {
	EscrowID                    string
	StateRootAndProtocolVersion string
	Config                      SessionConfig
	Group                       []SlotAssignment
	Balance                     uint64
	Fees                        uint64
	Phase                       SessionPhase
	FinalizeNonce               uint64
	Inferences                  map[uint64]*InferenceRecord
	HostStats                   map[uint32]*HostStats
	WarmKeys                    map[uint32]string
	LatestNonce                 uint64

	HeightSyncForcedStart         uint64
	HeightSyncForcedEnd           uint64
	HeightSyncCadenceSwallowUntil uint64
	HeightSyncSwallowFe           uint64
	HeightSyncTurnK               uint64
	HeightSyncTurnSlots           uint64
	HeightSyncTurnReason          string
	HeightSyncLastCompletedHeight uint64
	HeightSyncLatestTurnStart     uint64

	SealedAcc []byte `json:"sealed_acc,omitempty"`
}

type HeightSyncEscrowCommit struct {
	ForcedStart, ForcedEnd         uint64
	CadenceSwallowUntil, SwallowFe uint64
	TurnK, TurnSlots               uint64
	Reason                         string
}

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

// See README.md, "Diffs and records".
type Diff struct {
	Nonce         uint64
	Txs           []*DevshardTx
	UserSig       []byte
	PostStateRoot []byte
}

// Deprecated: decode-only journal row for old diffs.header_times_json.
type HeaderTimeRow struct {
	Height uint64 `json:"height"`
	Hash   []byte `json:"hash,omitempty"`
	TimeMs int64  `json:"time_ms"`
}

type DiffRecord struct {
	Diff
	StateHash    []byte
	Signatures   map[uint32][]byte
	WarmKeyDelta map[uint32]string
	CreatedAt    int64
	// Deprecated: legacy local-journal snapshot. Decode-only for old rows;
	// storage never writes these; apply ignores them. Not covered by UserSig.
	HeaderTimes      []HeaderTimeRow
	HeaderTimesKnown bool
}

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

type SlotAssignment struct {
	SlotID           uint32
	ValidatorAddress string
}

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
