package types

import "cosmossdk.io/collections"

const (
	// ModuleName defines the module name
	ModuleName = "inference"

	SettleSubAccount = "settled"
	OwedSubAccount   = "owed"

	// StoreKey defines the primary module store key
	StoreKey = ModuleName

	// MemStoreKey defines the in-memory store key
	MemStoreKey = "mem_inference"
	// TransientStoreKey defines the transient store key
	TransientStoreKey = "transient_inference"

	TopRewardPoolAccName     = "top_reward"
	PreProgrammedSaleAccName = "pre_programmed_sale"
	BridgeEscrowAccName      = "bridge_escrow"
)

// These prefixes should NEVER change, only increase
var (
	ParticipantsPrefix                = collections.NewPrefix(0)
	RandomSeedPrefix                  = collections.NewPrefix(1)
	PoCBatchPrefix                    = collections.NewPrefix(2)
	PoCValidationPref                 = collections.NewPrefix(3)
	DynamicPricingCurrentPrefix       = collections.NewPrefix(4)
	DynamicPricingCapacityPrefix      = collections.NewPrefix(5)
	ModelsPrefix                      = collections.NewPrefix(6)
	InferenceTimeoutPrefix            = collections.NewPrefix(7)
	InferenceValidationDetailsPrefix  = collections.NewPrefix(8)
	UnitOfComputePriceProposalPrefix  = collections.NewPrefix(9)
	EpochGroupDataPrefix              = collections.NewPrefix(10)
	EpochsPrefix                      = collections.NewPrefix(11)
	EffectiveEpochIndexPrefix         = collections.NewPrefix(12)
	EpochGroupValidationsPrefix       = collections.NewPrefix(13)
	InferencesPrefix                  = collections.NewPrefix(14)
	SettleAmountPrefix                = collections.NewPrefix(15)
	TopMinerPrefix                    = collections.NewPrefix(16)
	PartialUpgradePrefix              = collections.NewPrefix(17)
	EpochPerformanceSummaryPrefix     = collections.NewPrefix(18)
	TrainingExecAllowListPrefix       = collections.NewPrefix(19)
	TrainingStartAllowListPrefix      = collections.NewPrefix(20)
	PruningStatePrefix                = collections.NewPrefix(21)
	InferencesToPrunePrefix           = collections.NewPrefix(22)
	ActiveInvalidationsPrefix         = collections.NewPrefix(23)
	ExcludedParticipantsPrefix        = collections.NewPrefix(24)
	ConfirmationPoCEventsPrefix       = collections.NewPrefix(25)
	ActiveConfirmationPoCEventPrefix  = collections.NewPrefix(26)
	LastUpgradeHeightPrefix           = collections.NewPrefix(27)
	BridgeContractAddressesPrefix     = collections.NewPrefix(28)
	BridgeTransactionsPrefix          = collections.NewPrefix(29)
	WrappedTokenCodeIDPrefix          = collections.NewPrefix(30)
	WrappedTokenMetadataPrefix        = collections.NewPrefix(31)
	WrappedTokenContractsPrefix       = collections.NewPrefix(32)
	WrappedContractReverseIndexPrefix = collections.NewPrefix(33)
	LiquidityPoolPrefix               = collections.NewPrefix(34)
	LiquidityPoolApprovedTokensPrefix = collections.NewPrefix(35)
	ParticipantAllowListPrefix        = collections.NewPrefix(36)
	// Legacy PoC v2 prefixes -- key codec changed in v0.2.12 (added model_id).
	// Cleared by the v0.2.12 upgrade handler. Never used by new code.
	LegacyPoCValidationV2Prefix            = collections.NewPrefix(38)
	LegacyPoCV2StoreCommitPrefix           = collections.NewPrefix(39)
	LegacyMLNodeWeightDistributionPrefix   = collections.NewPrefix(40)
	PocV2EnabledEpochPrefix                = collections.NewPrefix(41)
	PoCValidationSnapshotPrefix            = collections.NewPrefix(42)
	PunishmentGraceEpochsPrefix            = collections.NewPrefix(43)
	ActiveParticipantsCachePrefix          = collections.NewPrefix(44)
	ModelLoadRollingWindowPrefix           = collections.NewPrefix(45)
	ModelInferenceCountRollingWindowPrefix = collections.NewPrefix(46)
	EpochGroupValidationEntryPrefix        = collections.NewPrefix(47)
	DevshardEscrowsPrefix                  = collections.NewPrefix(48)
	DevshardEscrowCounterPrefix            = collections.NewPrefix(49)
	DevshardEscrowEpochCountPrefix         = collections.NewPrefix(50)
	DevshardHostEpochStatsPrefix           = collections.NewPrefix(51)
	DevshardEscrowsByEpochPrefix           = collections.NewPrefix(52)
	PoCDelegationPrefix                    = collections.NewPrefix(53)
	PoCRefusalPrefix                       = collections.NewPrefix(54)
	PoCDirectIntentPrefix                  = collections.NewPrefix(55)
	DelegationSnapshotPrefix               = collections.NewPrefix(56)
	BootstrapDelegationSnapshotPrefix      = collections.NewPrefix(57)
	// Replacement PoC v2 prefixes with model-aware key codecs.
	// Introduced in v0.2.12; see Legacy* prefixes 38/39/40 above for the
	// cleared predecessors.
	PoCValidationV2Prefix           = collections.NewPrefix(58)
	PoCV2StoreCommitPrefix          = collections.NewPrefix(59)
	MLNodeWeightDistributionPrefix  = collections.NewPrefix(60)
	BridgeMintRefundsPrefix         = collections.NewPrefix(61)
	BridgeWithdrawalRefundsPrefix   = collections.NewPrefix(62)
	BridgeWithdrawalTokenRefsPrefix = collections.NewPrefix(63)
	// BridgeTransactionValidatorsPrefix indexes per-validator confirmations
	// for a bridge transaction. Split off of BridgeTransaction.Validators
	// (an inline []string) so each validator's confirmation tx pays constant
	// gas regardless of how many other validators have already confirmed.
	// Keyed by (chainId, blockNumber, contentHashPart, validator) — the
	// first three match BridgeTransactionsPrefix's triple (content-addressed,
	// not receipt-addressed, so conflict transactions at the same receipt
	// location get separate validator sets), the fourth is the validator's
	// canonical bech32 address.
	BridgeTransactionValidatorsPrefix = collections.NewPrefix(64)
	PreservedNodesSnapshotPrefix      = collections.NewPrefix(65)
	LatestPocStageRecipePrefix        = collections.NewPrefix(66)
	RetainedPocStageRecipePrefix      = collections.NewPrefix(67)
	// Maintenance window collections. Prefixes start at 100 to (a) leave room
	// for upstream's BridgeTransactionValidators (64) and PreservedNodesSnapshot (65)
	// which shipped first on gm/microrelease, and (b) avoid colliding with
	// legacy raw-byte string keys whose first byte falls in the ASCII letter
	// range (e.g. "GenesisOnlyData/value/" — 'G' = 71 — which collides with a
	// uint64-keyed collection iterator at prefix 71). Byte 100 ('d') is the
	// first ASCII letter not used as a leading byte of any current legacy
	// string key in this module; using 'd' onward keeps maintenance prefixes
	// safely outside the live legacy-key namespace.
	MaintenanceReservationsPrefix       = collections.NewPrefix(100)
	MaintenanceReservationCounterPrefix = collections.NewPrefix(101)
	MaintenanceStatesPrefix             = collections.NewPrefix(102)
	MaintenanceTransitionsPrefix        = collections.NewPrefix(103)
	// Index of currently-active maintenance reservations (key = reservationID).
	// Avoids O(M) full-scan of MaintenanceStates in the MaintenanceActive query.
	MaintenanceActiveIndexPrefix = collections.NewPrefix(104)
	// Index of currently-scheduled maintenance reservations (key = reservationID).
	// Lets concurrency / schedulability queries iterate only the bounded set
	// of scheduled reservations instead of every participant's MaintenanceState.
	MaintenanceScheduledIndexPrefix        = collections.NewPrefix(105)
	ClaimRecipientsPrefix                  = collections.NewPrefix(106)
	ClaimRecipientsByEpochPrefix           = collections.NewPrefix(107)
	DelegationRewardTransferSnapshotPrefix = collections.NewPrefix(108)
	// Prefix 109 was reserved for an unused period-base KeySet and is left
	// unused so it is not silently reused.
	DevshardApprovedVersionsPrefix = collections.NewPrefix(110)
	PoCChallengePrefix             = collections.NewPrefix(111)
	PoCChallengeCommitPrefix       = collections.NewPrefix(112)
	PoCChallengeValidationPrefix   = collections.NewPrefix(113)
	// 114 stays unused. v0.2.17 reserved it and this branch does not fill it.
	// ConfirmationPoCCleanupCursorPrefix is one key: the position of the
	// bounded confirmation-prefix cleanup. 115 is ASCII 's', the first byte of
	// the "stats/" keys, so a collection that walks this prefix decodes those
	// records. The cursor does not walk. A map or a counter must not live here.
	ConfirmationPoCCleanupCursorPrefix = collections.NewPrefix(115)
	// 116 stays unused. The warm-key log used it before v0.2.17's prefixes
	// were merged, and nothing on this upgrade has written it.
	// Pending inbound bridge records by (epoch, id), and the epochs to re-check
	// after a member is removed. 117-119 belong to v0.2.17.
	BridgePendingByEpochPrefix = collections.NewPrefix(117)
	BridgeRecheckEpochsPrefix  = collections.NewPrefix(118)
	BridgeRecheckRestartPrefix = collections.NewPrefix(119)
	// This branch continues after that block. Version policies are append-only
	// pass_count records keyed by version name. Moving the prefix hides rows
	// an older binary already wrote.
	DevshardVersionPoliciesPrefix = collections.NewPrefix(120)
	// Warm-key log: entries by (granter, id), and the live entry id per
	// (granter, grantee). The next-id counter is a string key, not prefix 115.
	WarmKeyLogPrefix       = collections.NewPrefix(121)
	WarmKeyLivePrefix      = collections.NewPrefix(122)
	WarmKeyLogNextIDPrefix = collections.NewPrefix("WarmKeyLogNextID/value/")
	// Key links stay at 144, where v0.2.17 put them.
	BridgeKeyLinksPrefix = collections.NewPrefix(144)
	AdditionalWorkPrefix = collections.NewPrefix(147)
	WorkOpenEpochPrefix  = collections.NewPrefix(148)
	// (epoch, participant) -> that participant's epoch models. PR 1929 uses 149.
	ActiveParticipantModelsPrefix = collections.NewPrefix(150)
	ParamsKey                     = []byte("p_inference")

	ReputationAggregatesPrefix = collections.NewPrefix(145)
)

func KeyPrefix(p string) []byte {
	return []byte(p)
}

const (
	TokenomicsDataKey  = "TokenomicsData/value/"
	GenesisOnlyDataKey = "GenesisOnlyData/value/"
	MLNodeVersionKey   = "MLNodeVersion/value/"
)

// TransientStore prefixes
var (
	FinishedInferenceQueueEntryPrefix = collections.NewPrefix(1)
	FinishedInferenceQueueNextSeqKey  = collections.NewPrefix(2)
	TransientSPRTValuesKey            = collections.NewPrefix(3)
	TransientEpochDataModelMetaKey    = collections.NewPrefix(4)
	TransientEpochDataModelWeightKey  = collections.NewPrefix(5)
	// Per-block declared gas already reserved for one capped fee group.
	// The transient store drops this at commit.
	TransientFeeGroupGasPrefix = collections.NewPrefix(6)
	// TransientTxCounterKey holds the app ante's tx position in the block (wasm env.transaction.index).
	TransientTxCounterKey = collections.NewPrefix(7)
)
