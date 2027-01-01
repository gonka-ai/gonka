package com.productscience.data

import com.google.gson.annotations.SerializedName
import java.math.BigDecimal
import java.time.Duration
import java.time.Instant

// We can add any internal state that we need to verify here,
// but let's only add what we need
data class AppExport(
    val appName: String,
    val appVersion: String,
    val genesisTime: Instant?,
    val initialHeight: Int,
    val appHash: String,
    val appState: AppState,
)

data class AppState(
    val bank: BankState,
    val gov: GovState,
    val inference: InferenceState,
    val restrictions: RestrictionsState,
)

data class InferenceState(
    val params: InferenceParams,
    val genesisOnlyParams: GenesisOnlyParams,
    val tokenomicsData: TokenomicsData,
    val modelList: List<ModelListItem>,
    /** Optional; testermint genesis overrides can seed WGNK unwrap bridge contracts. */
    val bridge: BridgeState? = null,
    @SerializedName("devshard_approved_versions")
    val devshardApprovedVersions: List<DevshardApprovedVersion>? = emptyList(),
)

/**
 * Mirrors inference genesis `bridge` (gogo json tags). Nested address fields use
 * proto `json:"chainId"` (camelCase), so pin SerializedName for cosmosJson.
 */
data class BridgeState(
    val contractAddresses: List<BridgeContractAddressEntry> = emptyList(),
)

data class BridgeContractAddressEntry(
    val id: String = "",
    @SerializedName("chainId")
    val chainId: String = "",
    val address: String = "",
)

data class TokenomicsData(
    val totalFees: Long,
    val totalSubsidies: Long,
    val totalRefunded: Long,
    val totalBurned: Long,
)

data class GenesisOnlyParams(
    val totalSupply: Long,
    val originatorSupply: Long,
    val standardRewardAmount: Long,
    val preProgrammedSaleAmount: Long,
    val supplyDenom: String,
    val maxIndividualPowerPercentage: Decimal?,
    val genesisGuardianEnabled: Boolean,
    val genesisGuardianNetworkMaturityThreshold: Long,
    val genesisGuardianMultiplier: Decimal?,
    val genesisGuardianAddresses: List<String>,
)

data class InferenceParamsWrapper(
    val params: InferenceParams,
)

data class InferenceParams(
    val epochParams: EpochParams,
    val validationParams: ValidationParams,
    val pocParams: PocParams,
    val tokenomicsParams: TokenomicsParams,
    val collateralParams: CollateralParams,
    @SerializedName("bitcoin_reward_params")
    val bitcoinRewardParams: BitcoinRewardParams? = null,
    @SerializedName("dynamic_pricing_params")
    val dynamicPricingParams: DynamicPricingParams? = null,
    @SerializedName("bandwidth_limits_params")
    val bandwidthLimitsParams: BandwidthLimitsParams? = null,
    @SerializedName("confirmation_poc_params")
    val confirmationPocParams: ConfirmationPoCParams? = null,
    @SerializedName("transfer_agent_access_params")
    val transferAgentAccessParams: TransferAgentAccessParams? = null,
    @SerializedName("devshard_escrow_params")
    val devshardEscrowParams: DevshardEscrowParams? = null,
    @SerializedName("fee_params")
    val feeParams: FeeParamsData? = null,
    @SerializedName("maintenance_params")
    val maintenanceParams: MaintenanceParams? = null,
    @SerializedName("delegation_params")
    val delegationParams: DelegationParams? = null,
    @SerializedName("poc_challenge_params")
    val pocChallengeParams: PocChallengeParams? = null,
    @SerializedName("bridge_reissue_params")
    val bridgeReissueParams: BridgeReissueParams? = null,
)

data class BridgeReissueParams(
    @SerializedName("allowed_targets")
    val allowedTargets: List<BridgeReissueTarget> = emptyList(),
)

data class BridgeReissueTarget(
    @SerializedName("chain_id")
    val chainId: String,
    @SerializedName("contract_address")
    val contractAddress: String,
)

data class FeeParamsData(
    @SerializedName("min_gas_price_ngonka")
    val minGasPriceNgonka: Long = 0,
    @SerializedName("base_validation_gas")
    val baseValidationGas: Long = 0,
    @SerializedName("gas_per_poc_count")
    val gasPerPocCount: Long = 0,
    @SerializedName("enabled_fee_groups")
    val enabledFeeGroups: List<String> = emptyList(),
    @SerializedName("groups")
    val groups: com.google.gson.JsonArray? = null,
)

data class DelegationParams(
    @SerializedName("deploy_window")
    val deployWindow: Long = 1,
    @SerializedName("refusal_penalty")
    val refusalPenalty: Decimal = Decimal(0, 0),
    @SerializedName("no_participation_penalty")
    val noParticipationPenalty: Decimal = Decimal(0, 0),
    @SerializedName("delegation_share")
    val delegationShare: Decimal = Decimal(0, 0),
    @SerializedName("w_threshold")
    val wThreshold: Decimal = Decimal(0, 0),
    @SerializedName("v_min")
    val vMin: Long = 0,
    @SerializedName("cap_factor")
    val capFactor: Decimal = Decimal(0, 0),
    @SerializedName("initial_model_id")
    val initialModelId: String = "",
    @SerializedName("max_model_voting_power_percentage")
    val maxModelVotingPowerPercentage: Decimal = Decimal(0, 0),
)

data class TokenomicsParams(
    val subsidyReductionInterval: Decimal,
    val subsidyReductionAmount: Decimal,
    val currentSubsidyPercentage: Decimal,
    @SerializedName("work_vesting_period")
    val workVestingPeriod: Long? = null,
    @SerializedName("reward_vesting_period") 
    val rewardVestingPeriod: Long? = null,
    @SerializedName("work_coins_burn_rate_bps")
    val workCoinsBurnRateBps: Int = 0,
)

data class BitcoinRewardParams(
    @SerializedName("use_bitcoin_rewards")
    val useBitcoinRewards: Boolean,
    @SerializedName("initial_epoch_reward")
    val initialEpochReward: Long,
    @SerializedName("decay_rate")
    val decayRate: Decimal,
    @SerializedName("genesis_epoch")
    val genesisEpoch: Long,
    @SerializedName("utilization_bonus_factor")
    val utilizationBonusFactor: Decimal,
    @SerializedName("full_coverage_bonus_factor") 
    val fullCoverageBonusFactor: Decimal,
    @SerializedName("partial_coverage_bonus_factor")
    val partialCoverageBonusFactor: Decimal
)

data class DynamicPricingParams(
    @SerializedName("stability_zone_lower_bound")
    val stabilityZoneLowerBound: Decimal,
    @SerializedName("stability_zone_upper_bound")
    val stabilityZoneUpperBound: Decimal,
    @SerializedName("price_elasticity")
    val priceElasticity: Decimal,
    @SerializedName("utilization_window_duration")
    val utilizationWindowDuration: Long,
    @SerializedName("min_per_token_price")
    val minPerTokenPrice: Long,
    @SerializedName("base_per_token_price")
    val basePerTokenPrice: Long,
    @SerializedName("grace_period_end_epoch")
    val gracePeriodEndEpoch: Long,
    @SerializedName("grace_period_per_token_price")
    val gracePeriodPerTokenPrice: Long,
)

data class EpochParams(
    val epochLength: Long,
    val epochMultiplier: Int,
    val epochShift: Int,
    val defaultUnitOfComputePrice: Long,
    val pocStageDuration: Long,
    val pocExchangeDuration: Long,
    val pocValidationDelay: Long,
    val pocValidationDuration: Long,
    val setNewValidatorsDelay: Long,
    val inferenceValidationCutoff: Long,
    val inferencePruningEpochThreshold: Long,
    val inferencePruningMax: Long,
    val pocPruningMax: Long,
    @SerializedName("poc_slot_allocation")
    val pocSlotAllocation: Decimal?,
    val confirmationPocSafetyWindow: Long,
)

data class Decimal(
    val value: Long,
    val exponent: Int,
) {
    fun toDouble(): Double {
        return value * Math.pow(10.0, exponent.toDouble())
    }

    override fun equals(other: Any?): Boolean {
        return this.toDouble() == (other as? Decimal)?.toDouble()
    }

    override fun hashCode(): Int = toDouble().hashCode()

    companion object {
        private fun fromNumber(number: Number): Decimal {
            val strValue = number.toString().replace(".0$".toRegex(), "")
            val decimalPos = strValue.indexOf('.')
            val exponent = if (decimalPos != -1) strValue.length - decimalPos - 1 else 0
            val scaleFactor = Math.pow(10.0, exponent.toDouble())
            val longValue = (number.toDouble() * scaleFactor).toLong()
            return Decimal(longValue, -exponent)
        }

        fun fromFloat(float: Float): Decimal = fromNumber(float)

        fun fromDouble(double: Double): Decimal = fromNumber(double)
    }
}

data class ValidationParams(
    val falsePositiveRate: Decimal,
    val minRampUpMeasurements: Int,
    val passValue: Decimal,
    val minValidationAverage: Decimal,
    val maxValidationAverage: Decimal,
    val expirationBlocks: Long,
    val epochsToMax: Long,
    val fullValidationTrafficCutoff: Long,
    val minValidationHalfway: Decimal,
    val minValidationTrafficCutoff: Long,
    val missPercentageCutoff: Decimal,
    val missRequestsPenalty: Decimal,
    val timestampExpiration: Long,
    val timestampAdvance: Long,
    @SerializedName("estimated_limits_per_block_kb")
    val estimatedLimitsPerBlockKb: Long,
    @SerializedName("invalid_reputation_preserve")
    val invalidReputationPreserve: Decimal?,
    @SerializedName("bad_participant_invalidation_rate")
    val badParticipantInvalidationRate: Decimal?,
    @SerializedName("invalidation_h_threshold")
    val invalidationHThreshold: Decimal?,
    @SerializedName("downtime_good_percentage")
    val downtimeGoodPercentage: Decimal?,
    @SerializedName("downtime_bad_percentage")
    val downtimeBadPercentage: Decimal?,
    @SerializedName("downtime_h_threshold")
    val downtimeHThreshold: Decimal?,
    @SerializedName("downtime_reputation_preserve")
    val downtimeReputationPreserve: Decimal?,
    @SerializedName("quick_failure_threshold")
    val quickFailureThreshold: Decimal?,
    @SerializedName("binom_test_p0")
    val binomTestP0: Decimal?,
    @SerializedName("claim_validation_enabled")
    val claimValidationEnabled: Boolean = false,
    @SerializedName("logprobs_mode")
    val logprobsMode: String = "",
)

data class BandwidthLimitsParams(
    @SerializedName("estimated_limits_per_block_kb")
    val estimatedLimitsPerBlockKb: Long,
    @SerializedName("kb_per_input_token")
    val kbPerInputToken: Decimal,
    @SerializedName("kb_per_output_token")
    val kbPerOutputToken: Decimal,
    @SerializedName("invalidations_limit")
    val invalidationsLimit: Long,
    @SerializedName("invalidations_sample_period")
    val invalidationsSamplePeriod: Long = 1,
    @SerializedName("invalidations_limit_curve")
    val invalidationsLimitCurve: Long,
    @SerializedName("minimum_concurrent_invalidations")
    val minimumConcurrentInvalidations: Long,
    @SerializedName("max_inferences_per_block")
    val maxInferencesPerBlock: Long? = null,
)

data class PocChallengeParams(
    @SerializedName("payment_ratio")
    val paymentRatio: Decimal? = Decimal.fromDouble(0.1),
    @SerializedName("max_active_challenges")
    val maxActiveChallenges: Long = 4,
    @SerializedName("min_punishable_segment_blocks")
    val minPunishableSegmentBlocks: Long = 300,
)

data class OpenPoCChallengesResponse(
    val challenges: List<OpenPoCChallenge> = emptyList(),
)

data class StoredPoCChallenge(
    val target: String = "",
    @SerializedName("start_height")
    val startHeight: Long = 0,
    val seed: String? = null,
    val challenger: String = "",
    @SerializedName("epoch_index")
    val epochIndex: Long = 0,
    @SerializedName("locked_payment")
    val lockedPayment: Long = 0,
    val state: String? = null,
    @SerializedName("expected_reward")
    val expectedReward: Long = 0,
)

data class OpenPoCChallenge(
    val challenge: StoredPoCChallenge? = null,
    val finish: Long = 0,
    val generating: Boolean = false,
    val commits: List<OpenPoCChallengeCommit> = emptyList(),
) {
    val target: String get() = challenge?.target.orEmpty()
    val startHeight: Long get() = challenge?.startHeight ?: 0
    val seed: String? get() = challenge?.seed
    val challenger: String get() = challenge?.challenger.orEmpty()
    val epochIndex: Long get() = challenge?.epochIndex ?: 0
    val lockedPayment: Long get() = challenge?.lockedPayment ?: 0
    val state: String? get() = challenge?.state

    fun isOpen(): Boolean {
        val kind = state.orEmpty()
        return kind.isEmpty() ||
            kind == "POC_CHALLENGE_STATE_OPEN" ||
            kind == "OPEN" ||
            kind == "0"
    }

    fun isPassed(): Boolean {
        val kind = state.orEmpty()
        return kind.contains("PASSED") || kind == "3"
    }

    fun isChallengeFailed(): Boolean {
        val kind = state.orEmpty()
        return kind.contains("CHALLENGE_FAILED") || kind == "1"
    }

    fun isAborted(): Boolean {
        val kind = state.orEmpty()
        return kind.contains("ABORTED") || kind == "2"
    }
}

data class OpenPoCChallengeCommit(
    val count: Long = 0,
    @SerializedName("model_id")
    val modelId: String = "",
    @SerializedName("poc_stage_start_block_height")
    val pocStageStartBlockHeight: Long = 0,
)

data class ConfirmationPoCParams(
    @SerializedName("expected_confirmations_per_epoch")
    val expectedConfirmationsPerEpoch: Long = 0,
    @SerializedName("alpha_threshold")
    val alphaThreshold: Decimal = Decimal(70, -2),  // 0.70
    @SerializedName("slash_fraction")
    val slashFraction: Decimal = Decimal(10, -2),  // 0.10
    @SerializedName("upgrade_protection_window")
    val upgradeProtectionWindow: Long = 2,  // Default: 500 blocks
)

data class TransferAgentAccessParams(
    @SerializedName("allowed_transfer_addresses")
    val allowedTransferAddresses: List<String> = emptyList(),
)

data class DevshardApprovedVersion(
    val name: String,
    val binary: String,
    val sha256: String,
)

data class DevshardApprovedVersionsWrapper(
    val versions: List<DevshardApprovedVersion>? = emptyList(),
)

data class DevshardEscrowParams(
    @SerializedName("min_amount")
    val minAmount: Long,
    @SerializedName("max_amount")
    val maxAmount: Long,
    @SerializedName("max_escrows_per_epoch")
    val maxEscrowsPerEpoch: Long,
    @SerializedName("group_size")
    val groupSize: Long,
    @SerializedName("allowed_creator_addresses")
    val allowedCreatorAddresses: List<String>? = emptyList(),
    @SerializedName("token_price")
    val tokenPrice: Long,
    @SerializedName("approved_versions")
    val approvedVersions: List<DevshardApprovedVersion>? = emptyList(),
    @SerializedName("max_nonce")
    val maxNonce: Long = 0,
    @SerializedName("default_inference_seal_grace_nonces")
    val defaultInferenceSealGraceNonces: Long = 0,
    @SerializedName("default_inference_seal_grace_seconds")
    val defaultInferenceSealGraceSeconds: Long = 0,
    @SerializedName("default_auto_seal_every_n_nonces")
    val defaultAutoSealEveryNNonces: Long = 0,
    @SerializedName("devshard_requests_enabled")
    val devshardRequestsEnabled: Boolean = true,
    @SerializedName("create_devshard_fee")
    val createDevshardFee: Long = 0,
    @SerializedName("fee_per_nonce")
    val feePerNonce: Long = 0,
    @SerializedName("refusal_timeout")
    val refusalTimeout: Long = 0,
    @SerializedName("execution_timeout")
    val executionTimeout: Long = 0,
    @SerializedName("validation_rate")
    val validationRate: Long = 0,
    @SerializedName("vote_threshold_factor")
    val voteThresholdFactor: Long = 0,
    @SerializedName("apply_sampled_pass_count")
    val applySampledPassCount: Boolean = false,
    @SerializedName("heightsync_timeout_clock")
    val heightsyncTimeoutClock: Boolean = false,
    @SerializedName("chat_frame_join")
    val chatFrameJoin: Long = 0,
    @SerializedName("chat_frame_sign_every")
    val chatFrameSignEvery: Long = 0,
)

data class PocParams(
    @SerializedName("poc_scheme")
    val pocScheme: String = "POC_SCHEME_PREFILL",
    val defaultDifficulty: Int,
    val validationSampleSize: Int,
    @SerializedName("poc_data_pruning_epoch_threshold")
    val pocDataPruningEpochThreshold: Long,
    @SerializedName("models")
    val models: List<PoCModelConfig> = emptyList(),
    @SerializedName("weight_scale_factor")
    val weightScaleFactor: Decimal? = null,
    @SerializedName("model_params")
    val modelParams: PoCModelParams? = null,
    @SerializedName("model_id")
    val modelId: String? = null,
    @SerializedName("seq_len")
    val seqLen: Long? = null,
    @SerializedName("poc_v2_enabled")
    val pocV2Enabled: Boolean = true,  // V2 enabled by default
    @SerializedName("confirmation_poc_v2_enabled")
    val confirmationPocV2Enabled: Boolean = true,  // V2 for confirmation PoC, enables migration mode
    @SerializedName("stat_test")
    val statTest: PoCStatTestParams? = null,
    @SerializedName("validation_slots")
    val validationSlots: Long = 2,
    @SerializedName("validation_vote_threshold_bps")
    val validationVoteThresholdBps: Long = 5000,
    @SerializedName("poc_normalization_enabled")
    val pocNormalizationEnabled: Boolean = false,  // Disabled by default in tests
    @SerializedName("dynamic_coefficient_params")
    val dynamicCoefficientParams: DynamicCoefficientParams? = null,
) {
    fun primaryModelConfig(): PoCModelConfig? {
        return models.firstOrNull()
    }

    val effectiveModelId: String?
        get() = primaryModelConfig()?.modelId

    val effectiveSeqLen: Long?
        get() = primaryModelConfig()?.let { model ->
            model.schemes?.firstOrNull { it.scheme == "POC_SCHEME_PREFILL" }?.seqLen ?: model.seqLen
        }
}

data class PoCModelConfig(
    @SerializedName("model_id")
    val modelId: String? = null,
    @SerializedName("seq_len")
    val seqLen: Long? = null,
    @SerializedName("stat_test")
    val statTest: PoCStatTestParams? = null,
    @SerializedName("weight_scale_factor")
    val weightScaleFactor: Decimal? = null,
    @SerializedName("penalty_start_epoch")
    val penaltyStartEpoch: Long = 0,
    @SerializedName("schemes")
    val schemes: List<PocSchemeParams>? = null,
)

data class PocSchemeParams(
    @SerializedName("scheme")
    val scheme: String = "POC_SCHEME_PREFILL",
    @SerializedName("seq_len")
    val seqLen: Long? = null,
    @SerializedName("decode_steps")
    val decodeSteps: Long = 0,
    @SerializedName("stat_test")
    val statTest: PoCStatTestParams? = null,
    @SerializedName("dynamic_coefficient")
    val dynamicCoefficient: DynamicCoefficientModelConfig? = null,
)

data class DynamicCoefficientModelConfig(
    @SerializedName("coeff_min")
    val coeffMin: Decimal? = null,
    @SerializedName("coeff_max")
    val coeffMax: Decimal? = null,
    @SerializedName("relative_difficulty")
    val relativeDifficulty: Decimal? = null,
    @SerializedName("target_share_bps")
    val targetShareBps: Long = 0,
)

data class DynamicCoefficientParams(
    @SerializedName("target_zone_bps")
    val targetZoneBps: Long = 0,
    @SerializedName("step_min")
    val stepMin: Decimal? = null,
    @SerializedName("step_max")
    val stepMax: Decimal? = null,
    @SerializedName("bootstrap_step_max")
    val bootstrapStepMax: Decimal? = null,
    @SerializedName("bootstrap_share_bps")
    val bootstrapShareBps: Long = 0,
)

data class PoCStatTestParams(
    @SerializedName("dist_threshold")
    val distThreshold: Decimal? = null,
    @SerializedName("p_mismatch")
    val pMismatch: Decimal? = null,
    @SerializedName("p_value_threshold")
    val pValueThreshold: Decimal? = null,
)

data class PoCModelParams(
    val dim: Int,
    @SerializedName("n_layers")
    val nLayers: Int,
    @SerializedName("n_heads")
    val nHeads: Int,
    @SerializedName("n_kv_heads")
    val nKvHeads: Int,
    @SerializedName("vocab_size")
    val vocabSize: Int,
    @SerializedName("ffn_dim_multiplier")
    val ffnDimMultiplier: Decimal,
    @SerializedName("multiple_of")
    val multipleOf: Int,
    @SerializedName("norm_eps")
    val normEps: Decimal,
    @SerializedName("rope_theta")
    val ropeTheta: Int,
    @SerializedName("use_scaled_rope")
    val useScaledRope: Boolean,
    @SerializedName("seq_len")
    val seqLen: Int,
    @SerializedName("r_target")
    val rTarget: Decimal,
)

data class GovState(
    val params: GovParams,
)

data class GovParams(
    val minDeposit: List<Coin>,
    val maxDepositPeriod: Duration,
    val votingPeriod: Duration,
    val quorum: Double,
    val threshold: Double,
    val vetoThreshold: Double,
    val minInitialDepositRatio: Double,
    val proposalCancelRatio: Double,
    val proposalCancelDest: String,
    val expeditedVotingPeriod: Duration,
    val expeditedThreshold: Double,
    val expeditedMinDeposit: List<Coin>,
    val burnVoteQuorum: Boolean,
    val burnProposalDepositPrevote: Boolean,
    val burnVoteVeto: Boolean,
    val minDepositRatio: Double,
)

data class BankState(
    val balances: List<BankBalance>,
    val supply: List<Coin>,
    val denomMetadata: List<DenomMetadata>,
)

data class BankBalance(
    val address: String,
    val coins: List<Coin>,
)

data class Coin(
    val denom: String,
    val amount: Long,
)

data class DenomMetadata(
    val description: String,
    val base: String,
    val display: String,
    val name: String,
    val symbol: String,
    val denomUnits: List<DenomUnit>,
) {
    fun convertAmount(
        amount: Long,
        fromDenom: String,
        toDenom: String? = null,
    ): Long {
        val finalToDenom = toDenom ?: this.base
        val fromUnit = this.denomUnits.find { it.denom == fromDenom }
            ?: throw IllegalArgumentException("Invalid 'from' denomination: $fromDenom")
        val toUnit = this.denomUnits.find { it.denom == finalToDenom }
            ?: throw IllegalArgumentException("Invalid 'to' denomination: $finalToDenom")

        val exponentDiff = fromUnit.exponent - toUnit.exponent
        val conversionFactor = BigDecimal.TEN.pow(exponentDiff)
        return conversionFactor.multiply(BigDecimal(amount)).toLong()
    }

}

data class DenomUnit(
    val denom: String,
    val exponent: Int,
)

data class ModelListItem(
    val proposedBy: String,
    val id: String,
    val unitsOfComputePerToken: String,
    val hfRepo: String,
    val hfCommit: String,
    val modelArgs: List<String>,
    val vRam: String,
    val throughputPerNonce: String,
    val validationThreshold: Decimal,
)

// -----------------------
// Restrictions Module (AppState wiring for E2E DSL)
// -----------------------

data class RestrictionsState(
    val params: RestrictionsParams,
)

data class RestrictionsParams(
    @SerializedName("restriction_end_block")
    val restrictionEndBlock: Long,
    @SerializedName("emergency_transfer_exemptions")
    val emergencyTransferExemptions: List<EmergencyTransferExemption> = emptyList(),
    @SerializedName("exemption_usage_tracking")
    val exemptionUsageTracking: List<ExemptionUsageEntry> = emptyList(),
)

data class EmergencyTransferExemption(
    @SerializedName("exemption_id")
    val exemptionId: String,
    @SerializedName("from_address")
    val fromAddress: String,
    @SerializedName("to_address")
    val toAddress: String,
    // String amount for consistency with on-chain proto/json (e.g., "1000")
    @SerializedName("max_amount")
    val maxAmount: String,
    @SerializedName("usage_limit")
    val usageLimit: Long,
    @SerializedName("expiry_block")
    val expiryBlock: Long,
    val justification: String,
)

data class ExemptionUsageEntry(
    @SerializedName("exemption_id")
    val exemptionId: String,
    @SerializedName("account_address")
    val accountAddress: String,
    @SerializedName("usage_count")
    val usageCount: Long,
)

// -----------------------
// Maintenance Window Parameters
// -----------------------
// Defaults below mirror the chain's Default* constants in
// inference-chain/x/inference/types/params.go (DefaultMaintenanceEnabled,
// DefaultMaintenanceMinScheduleLeadBlocks, DefaultMaintenanceMaxWindowBlocks,
// DefaultMaintenanceMaxConcurrentValidators, DefaultMaintenanceMaxConcurrentPowerBps,
// DefaultMaintenanceCreditCapBlocks, DefaultMaintenanceCreditEarnPerEpochBlocks).
// Keep the two sides in lockstep — testermint exercises real chain genesis,
// so any drift here will silently mask a bug rather than expose it.

data class MaintenanceParams(
    @SerializedName("maintenance_enabled")
    val maintenanceEnabled: Boolean = false,
    @SerializedName("maintenance_min_schedule_lead_blocks")
    val maintenanceMinScheduleLeadBlocks: Long = 100,
    @SerializedName("maintenance_max_window_blocks")
    val maintenanceMaxWindowBlocks: Long = 200,
    // Proto types are uint32 (range 0 .. 4_294_967_295). Kotlin Int is signed
    // and would overflow at 2_147_483_648. Widen to Long so any governance
    // value the chain accepts can round-trip without silent truncation.
    @SerializedName("maintenance_max_concurrent_validators")
    val maintenanceMaxConcurrentValidators: Long = 3,
    @SerializedName("maintenance_max_concurrent_power_bps")
    val maintenanceMaxConcurrentPowerBps: Long = 1000,
    @SerializedName("maintenance_credit_cap_blocks")
    val maintenanceCreditCapBlocks: Long = 400,
    @SerializedName("maintenance_credit_earn_per_successful_epoch_blocks")
    val maintenanceCreditEarnPerSuccessfulEpochBlocks: Long = 20,
)
