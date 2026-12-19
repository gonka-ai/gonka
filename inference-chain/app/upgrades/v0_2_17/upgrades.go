// Package v0_2_17 prepares the transitional PREFILL and permanent DECODE recipes,
// writes the epoch-validation admission caps, stores the DKG slot quorum, and
// enables the wasm fee group.
//
// Moves flat recipes and dynamic coefficients into PREFILL blocks, adds DECODE
// templates, and preserves poc_scheme. Pre-v0.2.16 static weight factors remain
// on the model. Admission defaults are written when stored params do not have
// them yet, then retained accounts and weights are repaired. After migrations,
// the wasm and ibc fee groups are enabled at 1000 ngonka/gas, the epoch fee group
// carries the new store-commit key price, the onboarding fee group is enabled, and
// WASM and IBC receive a 10,000,000 declared-gas ceiling. block.max_gas stays unchanged.
// The vesting fee group is enabled with its own price, a declared-gas ceiling
// and a gas rate per message byte, and the transaction admission params are
// written: the signer account limit and the message types a contract may not send.
// x/group proposals are disabled and the interchain account host gets an
// explicit allow list, because both run messages that skip the ante checks.
package v0_2_17

import (
	"context"
	"fmt"
	"slices"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	blskeeper "github.com/productscience/inference/x/bls/keeper"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// wasmMinGasPriceNgonka is the activation price for the wasm fee group.
// At 1000 ngonka/gas a transaction at the 10,000,000 gas ceiling pays 10 GNK.
const wasmMinGasPriceNgonka uint64 = 1000

// ibcMinGasPriceNgonka is the activation price for the ibc fee group. It is
// the wasm price: an IBC packet can run a contract, so a lower price here
// would be a cheaper way to buy contract gas. A priced group also means the
// 10,000,000 gas block budget cannot be taken by a zero-fee transaction.
const ibcMinGasPriceNgonka = wasmMinGasPriceNgonka

// onboardingMinGasPriceNgonka stays at the cosmos group rate.
const onboardingMinGasPriceNgonka uint64 = 1

// devshardMinGasPriceNgonka is the activation price for the devshard fee
// group, the cosmos group rate. The gateway signs 1,000,000 ngonka at a
// 500,000 gas limit, which is 2 ngonka per gas.
const devshardMinGasPriceNgonka uint64 = 1

func CreateUpgradeHandler(
	mm *module.Manager,
	configurator module.Configurator,
	k keeper.Keeper,
	blsKeeper blskeeper.Keeper,
	disabledMsgs MsgDisableList,
	icaHost ICAHostKeeper,
) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, plan upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		k.LogInfo("starting upgrade", types.Upgrades, "version", UpgradeName)

		// The DKG quorum fields do not exist on earlier params. Write 1/2,
		// or the fraction in plan.Info when both fields are present.
		if err := MigrateDKGQuorum(ctx, blsKeeper, plan.Info); err != nil {
			return nil, err
		}

		// Existing chains have no epoch_validation_params field. Write the
		// admission defaults before the audit so this block reads the governed caps.
		if err := migrateEpochValidationParams(ctx, k); err != nil {
			return nil, err
		}

		// Capability state can already exist even when the version map entry is
		// missing. Set it explicitly so RunMigrations does not re-run InitGenesis.
		if _, ok := fromVM["capability"]; !ok {
			fromVM["capability"] = mm.Modules["capability"].(module.HasConsensusVersion).ConsensusVersion()
		}

		// Canonical-account validation finishes before any audit write. Distribution
		// and epoch-group rewrites then run before this block's epoch stage.
		if err := k.RepairEpochValidationState(ctx); err != nil {
			return nil, err
		}

		// Stored fee params are the v0.2.16 tree. DefaultFeeParams is not
		// reapplied. Write the ceilings before any params.Validate call.
		if err := ensureGroupGasCeilings(ctx, k); err != nil {
			return fromVM, err
		}

		if err := migratePocSchemeBlocks(ctx, k); err != nil {
			return fromVM, err
		}
		if err := freezeActiveEpochRecipe(ctx, k); err != nil {
			return fromVM, err
		}

		// Void the inbound records that must never pay out, before the backfill
		// below can index them for the re-check. Any error stops the upgrade:
		// a partial void followed by the re-check would pay untrusted claims.
		if err := voidUntrustedBridgeTransactions(ctx, k); err != nil {
			return fromVM, err
		}

		// Index records left pending before the recheck existed; EndBlock re-evaluates them.
		if n, err := k.BackfillBridgePendingIndex(ctx); err != nil {
			k.LogError("bridge pending backfill failed", types.Upgrades, "error", err)
		} else {
			k.LogInfo("bridge pending backfill", types.Upgrades, "records", n)
		}

		// This binary ships wasmd v0.54.12 and wasmvm v2.2.11, which also selects
		// ibc-go v8.8.0 and CometBFT v0.38.27. Wasm ConsensusVersion stays 4 and
		// ibc stays 6, so RunMigrations does not touch that state. Reply
		// call-depth limiting, pin/unpin gas, stricter ICA ProtoJSON checks, and
		// rejection of contract messages with duplicate JSON keys or unpaired
		// surrogates take effect here.
		toVM, err := mm.RunMigrations(ctx, configurator, fromVM)
		if err != nil {
			return toVM, err
		}

		// Migration 14 may replace a nil or empty fee tree from DefaultFeeParams.
		// Re-apply the ceilings so that result still has WASM and IBC.
		if err := ensureGroupGasCeilings(ctx, k); err != nil {
			return toVM, err
		}
		// The signer/stage validation cap is gone in this binary, so the epoch
		// fee group must carry the new store-commit key price in the same upgrade.
		if err := enableWasmFeeGroup(ctx, k); err != nil {
			return toVM, err
		}
		if err := enableIbcFeeGroup(ctx, k); err != nil {
			return toVM, err
		}
		if err := updateEpochFeeGroup(ctx, k); err != nil {
			return toVM, err
		}
		if err := enableOnboardingFeeGroup(ctx, k); err != nil {
			return toVM, err
		}
		// MsgSettleDevshardEscrow leaves the network-duty list in this binary,
		// so its group is priced in the same upgrade.
		if err := enableDevshardFeeGroup(ctx, k); err != nil {
			return toVM, err
		}
		// The vesting group limits the account a vesting-create message can
		// create, and the admission params limit the account a transaction
		// may name. The first keeps new accounts below the second, so both
		// are written in the same upgrade.
		if err := enableVestingFeeGroup(ctx, k); err != nil {
			return toVM, err
		}
		if err := migrateTxAdmissionParams(ctx, k); err != nil {
			return toVM, err
		}

		// Routes that run messages without ante: see ante_bypass_routes.go.
		if err := DisableGroupProposals(ctx, disabledMsgs); err != nil {
			return toVM, err
		}
		if err := RestrictICAHostMessages(ctx, icaHost); err != nil {
			return toVM, err
		}
		k.LogInfo("closed ante bypass routes", types.Upgrades,
			"disabled_msgs", GroupProposalMsgTypes,
			"ica_host_allow_messages", ICAHostAllowMessages)

		k.LogInfo("successfully upgraded", types.Upgrades, "version", UpgradeName)
		return toVM, nil
	}
}

// enableWasmFeeGroup turns on the compiled wasm fee group at
// wasmMinGasPriceNgonka. Epoch and cosmos groups already on the chain are
// left in place. A wasm price already set above zero is kept.
// Liquidity-pool execute bypass stays a separate ante decorator and is not
// changed here.
func enableWasmFeeGroup(ctx context.Context, k keeper.Keeper) error {
	return enableCappedFeeGroup(ctx, k, types.FeeGroupWasm, wasmMinGasPriceNgonka)
}

// enableIbcFeeGroup turns on the compiled ibc fee group at
// ibcMinGasPriceNgonka. The group has a block budget, and a budget on a
// free group lets one zero-fee transaction take it every block. Relayers
// and IBC transfers pay this price from the upgrade height.
func enableIbcFeeGroup(ctx context.Context, k keeper.Keeper) error {
	return enableCappedFeeGroup(ctx, k, types.FeeGroupIBC, ibcMinGasPriceNgonka)
}

// enableCappedFeeGroup adds a capped group to enabled_fee_groups at price.
// A price already set above zero is kept, and so is a ceiling already set.
func enableCappedFeeGroup(ctx context.Context, k keeper.Keeper, name string, price uint64) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if params.FeeParams == nil {
		params.FeeParams = types.DefaultFeeParams()
	}
	fp := params.FeeParams

	group := fp.GroupByName(name)
	if group == nil {
		group = &types.FeeGroup{Name: name, MinGasPrice: price}
		fp.Groups = append(fp.Groups, group)
	} else if group.MinGasPrice == 0 {
		group.MinGasPrice = price
	}
	if group.MaxGas == 0 {
		group.MaxGas = types.MaxGroupGas
	}
	if !slices.Contains(fp.EnabledFeeGroups, name) {
		fp.EnabledFeeGroups = append(fp.EnabledFeeGroups, name)
	}
	if err := fp.Validate(); err != nil {
		return err
	}

	k.LogInfo("enabled capped fee group", types.Upgrades,
		"group", name,
		"min_gas_price", group.MinGasPrice,
		"enabled_fee_groups", fp.EnabledFeeGroups)
	return k.SetParams(ctx, params)
}

// ensureGroupGasCeilings writes the WASM and IBC declared-gas ceilings.
// Either group is created when missing. Prices are set separately by
// enableWasmFeeGroup and enableIbcFeeGroup. Every other group keeps
// max_gas at 0.
func ensureGroupGasCeilings(ctx context.Context, k keeper.Keeper) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if params.FeeParams == nil {
		params.FeeParams = types.DefaultFeeParams()
	}
	fp := params.FeeParams
	for _, name := range []string{types.FeeGroupWasm, types.FeeGroupIBC} {
		group := fp.GroupByName(name)
		if group == nil {
			group = &types.FeeGroup{Name: name}
			fp.Groups = append(fp.Groups, group)
		}
		group.MaxGas = types.MaxGroupGas
	}
	for _, group := range fp.Groups {
		if group == nil || types.IsRequiredCappedFeeGroup(group.Name) {
			continue
		}
		group.MaxGas = 0
	}
	if err := fp.Validate(); err != nil {
		return err
	}
	k.LogInfo("set wasm and ibc gas ceilings", types.Upgrades,
		"max_gas", types.MaxGroupGas,
		"enabled_fee_groups", fp.EnabledFeeGroups)
	return k.SetParams(ctx, params)
}

// updateEpochFeeGroup writes the activation price for a newly inserted
// (stage, participant, model) store-commit key on the epoch fee group.
// The price is a static rule. stored_delta stays the count rate. The
// signer/stage validation cap is not enforced by this binary, so this
// upgrade must not finish while new keys are still free.
func updateEpochFeeGroup(ctx context.Context, k keeper.Keeper) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if params.FeeParams == nil {
		params.FeeParams = types.DefaultFeeParams()
	}
	fp := params.FeeParams
	group := fp.GroupByName(types.FeeGroupEpoch)
	if group == nil {
		return fmt.Errorf("epoch fee group missing; refusing to activate without a new-key charge")
	}
	storeURL := sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{})
	var delta, staticRule *types.MsgGasRule
	for _, rule := range group.Msgs {
		if rule == nil || rule.TypeUrl != storeURL {
			continue
		}
		if rule.GetStoredDelta() != nil {
			delta = rule
		}
		if rule.GetStatic() != nil {
			staticRule = rule
		}
	}
	if delta == nil {
		return fmt.Errorf("store commit fee rule missing; refusing to activate without a new-key charge")
	}
	if staticRule == nil {
		staticRule = &types.MsgGasRule{TypeUrl: storeURL}
		group.Msgs = append(group.Msgs, staticRule)
	}
	staticRule.Base = nil
	staticRule.Func = &types.MsgGasRule_Static{
		Static: &types.StaticParams{Gas: types.StoreCommitGasPerNewKey},
	}
	if err := fp.Validate(); err != nil {
		return err
	}
	k.LogInfo("updated epoch fee group", types.Upgrades,
		"static_gas", staticRule.GetStatic().GetGas(),
		"ngonka_per_key_at_price_1", staticRule.GetStatic().GetGas())
	return k.SetParams(ctx, params)
}

// enableOnboardingFeeGroup turns on the onboarding fee group at 1 ngonka
// per gas and sets the one-time creation surcharge. Updating an existing
// participant does not pay that surcharge. This does not change the epoch
// fee group's StoreCommit period base or static new-key gas.
func enableOnboardingFeeGroup(ctx context.Context, k keeper.Keeper) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if params.FeeParams == nil {
		params.FeeParams = types.DefaultFeeParams()
	}
	fp := params.FeeParams
	group := fp.GroupByName(types.FeeGroupOnboarding)
	if group == nil {
		group = &types.FeeGroup{Name: types.FeeGroupOnboarding, MinGasPrice: onboardingMinGasPriceNgonka}
		fp.Groups = append(fp.Groups, group)
	} else if group.MinGasPrice == 0 {
		group.MinGasPrice = onboardingMinGasPriceNgonka
	}
	submitURL := sdk.MsgTypeURL(&types.MsgSubmitNewParticipant{})
	var rule *types.MsgGasRule
	for _, candidate := range group.Msgs {
		if candidate != nil && candidate.TypeUrl == submitURL {
			rule = candidate
			break
		}
	}
	if rule == nil {
		rule = &types.MsgGasRule{TypeUrl: submitURL}
		group.Msgs = append(group.Msgs, rule)
	}
	rule.Func = &types.MsgGasRule_Static{
		Static: &types.StaticParams{Gas: types.NewParticipantGas},
	}
	if !slices.Contains(fp.EnabledFeeGroups, types.FeeGroupOnboarding) {
		fp.EnabledFeeGroups = append(fp.EnabledFeeGroups, types.FeeGroupOnboarding)
	}
	if err := fp.Validate(); err != nil {
		return err
	}
	k.LogInfo("enabled onboarding fee group", types.Upgrades,
		"min_gas_price", group.MinGasPrice,
		"static_gas", rule.GetStatic().GetGas(),
		"enabled_fee_groups", fp.EnabledFeeGroups)
	return k.SetParams(ctx, params)
}

// enableDevshardFeeGroup turns on the devshard fee group at
// devshardMinGasPriceNgonka. It prices MsgCreateDevshardEscrow,
// MsgSettleDevshardEscrow and MsgSetDevshardRequestsEnabled. A price
// already stored for the group is kept. The group has no gas ceiling.
func enableDevshardFeeGroup(ctx context.Context, k keeper.Keeper) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if params.FeeParams == nil {
		params.FeeParams = types.DefaultFeeParams()
	}
	fp := params.FeeParams
	group := fp.GroupByName(types.FeeGroupDevshard)
	if group == nil {
		group = &types.FeeGroup{Name: types.FeeGroupDevshard, MinGasPrice: devshardMinGasPriceNgonka}
		fp.Groups = append(fp.Groups, group)
	} else if group.MinGasPrice == 0 {
		group.MinGasPrice = devshardMinGasPriceNgonka
	}
	if !slices.Contains(fp.EnabledFeeGroups, types.FeeGroupDevshard) {
		fp.EnabledFeeGroups = append(fp.EnabledFeeGroups, types.FeeGroupDevshard)
	}
	if err := fp.Validate(); err != nil {
		return err
	}
	k.LogInfo("enabled devshard fee group", types.Upgrades,
		"min_gas_price", group.MinGasPrice,
		"enabled_fee_groups", fp.EnabledFeeGroups)
	return k.SetParams(ctx, params)
}

// enableVestingFeeGroup turns on the vesting fee group: the three
// vesting-create messages, which were in the cosmos group before this
// binary. It writes the price, the declared-gas ceiling and a msg_bytes rule
// for each message, from types.VestingFeeGroup. A price or a msg_bytes rule
// already stored is kept. The ceiling is always written here:
// ensureGroupGasCeilings clears it earlier in this handler.
//
// It must run in the upgrade that ships the group: until the group is
// enabled its messages pay no fee, and until it has a ceiling and the rules
// nothing limits the account a message can create.
func enableVestingFeeGroup(ctx context.Context, k keeper.Keeper) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if params.FeeParams == nil {
		params.FeeParams = types.DefaultFeeParams()
	}
	fp := params.FeeParams
	want := types.VestingFeeGroup()

	group := fp.GroupByName(types.FeeGroupVesting)
	if group == nil {
		group = &types.FeeGroup{Name: types.FeeGroupVesting}
		fp.Groups = append(fp.Groups, group)
	}
	if group.MinGasPrice == 0 {
		group.MinGasPrice = want.MinGasPrice
	}
	group.MaxGas = want.MaxGas
	for _, rule := range want.Msgs {
		stored := false
		for _, candidate := range group.Msgs {
			if candidate != nil && candidate.TypeUrl == rule.TypeUrl && candidate.GetMsgBytes() != nil {
				stored = true
				break
			}
		}
		if !stored {
			group.Msgs = append(group.Msgs, rule)
		}
	}
	if !slices.Contains(fp.EnabledFeeGroups, types.FeeGroupVesting) {
		fp.EnabledFeeGroups = append(fp.EnabledFeeGroups, types.FeeGroupVesting)
	}
	if err := fp.Validate(); err != nil {
		return err
	}
	k.LogInfo("enabled vesting fee group", types.Upgrades,
		"min_gas_price", group.MinGasPrice,
		"max_gas", group.MaxGas,
		"gas_per_msg_byte", types.VestingGasPerMsgByte,
		"enabled_fee_groups", fp.EnabledFeeGroups)
	return k.SetParams(ctx, params)
}

// migrateTxAdmissionParams writes the transaction admission params when the
// stored params do not have them yet: the signer account limit, and the
// vesting messages as types a contract may not send. A value governance
// stored later is left in place.
func migrateTxAdmissionParams(ctx context.Context, k keeper.Keeper) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if params.TxAdmissionParams != nil {
		return nil
	}
	params.TxAdmissionParams = types.DefaultTxAdmissionParams()
	k.LogInfo("wrote tx admission params", types.Upgrades,
		"max_signer_account_bytes", params.TxAdmissionParams.MaxSignerAccountBytes,
		"contract_blocked_msg_prefixes", params.TxAdmissionParams.ContractBlockedMsgPrefixes)
	return k.SetParams(ctx, params)
}

// migrateEpochValidationParams writes the admission caps when the stored
// params do not have them yet. A missing acceptance floor is filled with the
// historical raw-weight gate. A later governance value is left in place.
func migrateEpochValidationParams(ctx context.Context, k keeper.Keeper) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if params.EpochValidationParams == nil {
		params.EpochValidationParams = types.DefaultEpochValidationParams()
		return k.SetParams(ctx, params)
	}
	if params.EpochValidationParams.MinEpochAcceptanceWeight >= 1 {
		return nil
	}
	params.EpochValidationParams.MinEpochAcceptanceWeight = types.DefaultMinEpochAcceptanceWeight
	return k.SetParams(ctx, params)
}

func freezeActiveEpochRecipe(ctx context.Context, k keeper.Keeper) error {
	epoch, found := k.GetEffectiveEpoch(ctx)
	if !found || epoch == nil {
		return fmt.Errorf("cannot freeze upgrade recipe: effective epoch not found")
	}
	height := epoch.PocStartBlockHeight
	if participants, ok := k.GetActiveParticipants(ctx, epoch.Index); ok {
		height = participants.PocStartBlockHeight
	}
	_, err := k.FreezePocStageRecipe(ctx, height)
	return err
}

// migratePocSchemeBlocks moves flat fields into PREFILL blocks and clears them.
// The upgrade fails if any model cannot be converted.
func migratePocSchemeBlocks(ctx context.Context, k keeper.Keeper) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if params.PocParams == nil {
		return nil
	}
	for _, model := range params.PocParams.Models {
		if model == nil {
			return fmt.Errorf("poc scheme migration: models contains a nil entry")
		}
		if model.SeqLen <= 0 {
			return fmt.Errorf("model %q has invalid prefill seq_len %d", model.ModelId, model.SeqLen)
		}
		model.Schemes = []*types.PocSchemeParams{
			{
				Scheme:             types.PocScheme_POC_SCHEME_PREFILL,
				SeqLen:             model.SeqLen,
				StatTest:           pinFraudAlpha(model.StatTest),
				DynamicCoefficient: model.DynamicCoefficient,
			},
			decodeScheme(model.ModelId),
		}
		model.SeqLen = 0
		model.StatTest = nil
		model.DynamicCoefficient = nil
	}
	if err := params.Validate(); err != nil {
		return fmt.Errorf("poc scheme migration produced invalid params: %w", err)
	}
	if err := k.SetParams(ctx, params); err != nil {
		return err
	}
	k.LogInfo("migrated prefill scheme blocks", types.Upgrades, "models", len(params.PocParams.Models))
	return nil
}
