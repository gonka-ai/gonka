package bridge

// See README.md, "Escrows and groups".
type MainnetBridge interface {
	OnEscrowCreated(escrow EscrowInfo) error
	OnSettlementProposed(escrowID string, stateRoot []byte, nonce uint64) error
	OnSettlementFinalized(escrowID string) error

	GetEscrow(escrowID string) (*EscrowInfo, error)
	GetHostInfo(address string) (*HostInfo, error)
	GetValidationThreshold(epochID uint64, modelID string) (*Decimal, error)
	VerifyWarmKey(warmAddress, validatorAddress string) (bool, error)

	SubmitDisputeState(escrowID string, stateRoot []byte, nonce uint64, sigs map[uint32][]byte) error
}

type EscrowInfo struct {
	EscrowID                  string
	Amount                    uint64
	CreatorAddress            string
	AppHash                   []byte
	Slots                     []string
	ModelID                   string
	TokenPrice                uint64
	CreateDevshardFee         uint64
	FeePerNonce               uint64
	InferenceSealGraceNonces  uint32
	InferenceSealGraceSeconds uint32
	AutoSealEveryNNonces      uint32
	ValidationRate            uint32
	VoteThresholdFactor       uint32
	RefusalTimeout            int64
	ExecutionTimeout          int64
	HeightsyncTimeoutClock    bool
	ChatFrameJoin             uint32
	ChatFrameSignEvery        uint32
	EpochID                   uint64
	Settled                   bool
}

type HostInfo struct {
	Address string
	URL     string
}

type Decimal struct {
	Value    int64 `json:"value,string"`
	Exponent int32 `json:"exponent"`
}
