package storage

import (
	"errors"

	"devshard/types"
)

var ErrSessionNotFound = errors.New("session not found")

var ErrSessionNotActive = errors.New("session not active")

var ErrSessionEpochConflict = errors.New("session epoch conflict")

var ErrSessionVersionRequired = errors.New("session version required")

var ErrSessionVersionConflict = errors.New("session version conflict")

var ErrEscrowBackendConflict = errors.New("escrow exists in multiple storage backends")

var ErrSnapshotNotFound = errors.New("snapshot not found")

var ErrEpochPruned = errors.New("epoch already pruned")

var ErrEscrowCacheNotFound = errors.New("escrow cache not found")

var ErrStorageIndexRebuilding = errors.New("devshard postgres session index is rebuilding")

// See docs/storage.md, "Partitioning and routing".
type Storage interface {
	CreateSession(params CreateSessionParams) error
	MarkSettled(escrowID string) error
	ListActiveSessions() ([]ActiveSession, error)
	AppendDiff(escrowID string, rec types.DiffRecord) error
	GetDiffs(escrowID string, fromNonce, toNonce uint64) ([]types.DiffRecord, error)
	GetDiffWires(escrowID string, fromNonce, toNonce uint64) ([]types.DiffWire, error)
	DiffSizes(escrowID string, fromNonce, toNonce uint64, limit int) ([]DiffSize, error)
	DiffStateHash(escrowID string, nonce uint64) (hash []byte, ok bool, err error)
	AddSignature(escrowID string, nonce uint64, slotID uint32, sig []byte) error
	GetSignatures(escrowID string, nonce uint64) (map[uint32][]byte, error)
	GetSessionMeta(escrowID string) (*SessionMeta, error)
	MarkFinalized(escrowID string, nonce uint64) error
	LastFinalized(escrowID string) (uint64, error)
	SaveSnapshot(escrowID string, nonce uint64, data []byte) error
	LoadSnapshot(escrowID string) (nonce uint64, data []byte, err error)
	InsertSealedInference(escrowID string, row InferenceRow) error
	InsertSealedInferences(escrowID string, rows []InferenceRow) error
	BulkInsertSealedInferences(escrowID string, rows []InferenceRow) error
	GetSealedInference(escrowID string, inferenceID uint64) (InferenceRow, bool, error)
	DeleteSealedInferences(escrowID string) error
	SealedInferenceIDs(escrowID string) (map[uint64]uint64, error)
	ClearValidationObs(escrowID string) error
	SetValidationObsRebuildPending(escrowID string, pending bool) error
	ValidationObsRebuildPending(escrowID string) (bool, error)
	LockValidationObsRebuild(escrowID string) (unlock func(), acquired bool, err error)
	RecordValidationsAppliedOnce(escrowID string, entries []ValidationObsEntry) error
	DrainInferenceValidationObs(escrowID string, inferenceID uint64) error
	DrainInferenceValidationObsBatch(escrowID string, inferenceIDs []uint64) error
	GetValidationObservability(escrowID string) ([]SlotValidationObs, error)
	PutEscrowCache(info EscrowCacheInfo) error
	GetEscrowCache(escrowID string) (*EscrowCacheInfo, error)
	DeleteEscrowCache(escrowID string) error
	PruneEpoch(epochID uint64) error
	Close() error
}

type EscrowCacheInfo struct {
	EscrowID                  string            `json:"escrow_id"`
	Amount                    uint64            `json:"amount"`
	CreatorAddress            string            `json:"creator_address"`
	AppHash                   []byte            `json:"app_hash"`
	Slots                     []string          `json:"slots"`
	TokenPrice                uint64            `json:"token_price"`
	CreateDevshardFee         uint64            `json:"create_devshard_fee"`
	FeePerNonce               uint64            `json:"fee_per_nonce"`
	InferenceSealGraceNonces  uint32            `json:"inference_seal_grace_nonces"`
	InferenceSealGraceSeconds uint32            `json:"inference_seal_grace_seconds"`
	AutoSealEveryNNonces      uint32            `json:"auto_seal_every_n_nonces"`
	ValidationRate            uint32            `json:"validation_rate"`
	VoteThresholdFactor       uint32            `json:"vote_threshold_factor"`
	RefusalTimeout            int64             `json:"refusal_timeout,omitempty"`
	ExecutionTimeout          int64             `json:"execution_timeout,omitempty"`
	HeightsyncTimeoutClock    bool              `json:"heightsync_timeout_clock,omitempty"`
	ChatFrameJoin             uint32            `json:"chat_frame_join,omitempty"`
	ChatFrameSignEvery        uint32            `json:"chat_frame_sign_every,omitempty"`
	EpochID                   uint64            `json:"epoch_id"`
	SlotURLs                  map[string]string `json:"slot_urls,omitempty"`
	CachedAt                  int64             `json:"cached_at,omitempty"`
}

type ValidationObsEntry struct {
	InferenceID uint64
	SlotID      uint32
}

type SlotValidationObs struct {
	SlotID               uint32
	RequiredValidations  uint32
	CompletedValidations uint32
}

type CreateSessionParams struct {
	EscrowID       string
	EpochID        uint64
	Version        string
	CreatorAddr    string
	Config         types.SessionConfig
	Group          []types.SlotAssignment
	InitialBalance uint64
}

type SessionMeta struct {
	EscrowID       string
	EpochID        uint64
	Version        string
	CreatorAddr    string
	Config         types.SessionConfig
	Group          []types.SlotAssignment
	InitialBalance uint64
	LatestNonce    uint64
	LastFinalized  uint64
	Status         string
}

type ActiveSession struct {
	EscrowID string
	EpochID  uint64
}

type InferenceRow struct {
	InferenceID             uint64
	SealedNonce             uint64
	ObsPresent              bool
	SealedStatus            uint32
	SealedExecutorSlot      uint32
	SealedVotesValid        uint32
	SealedVotesInvalid      uint32
	SealedValidatedBy       []byte
	SealedModel             string
	SealedPromptHash        []byte
	SealedResponseHash      []byte
	SealedInputLength       uint64
	SealedMaxTokens         uint64
	SealedInputTokens       uint64
	SealedOutputTokens      uint64
	SealedReservedCost      uint64
	SealedActualCost        uint64
	SealedStartedAtHeight   int64
	SealedConfirmedAtHeight int64
}
