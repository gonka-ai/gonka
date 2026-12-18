package inference

import (
	"fmt"
	"log"
	"strings"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/productscience/inference/x/inference/epochgroup"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// IgnoreDuplicateDenomRegistration can be toggled by tests to suppress the
// "denom already registered" error that arises from the Cosmos-SDK's global
// denom registry when multiple tests within the same process call InitGenesis.
//
// In production code this flag MUST remain false so that duplicate
// registrations still panic.
var IgnoreDuplicateDenomRegistration bool

// InitGenesis initializes the module's state from a provided genesis state.
func InitGenesis(ctx sdk.Context, k keeper.Keeper, genState types.GenesisState) {
	// Observability: start of InitGenesis
	k.LogInfo("InitGenesis: starting module genesis", types.System)
	InitGenesisEpoch(ctx, k)

	InitHoldingAccounts(ctx, k, genState)

	// Init empty TokenomicsData
	k.SetTokenomicsData(ctx, types.TokenomicsData{})
	err := k.PruningState.Set(ctx, types.PruningState{})
	if err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}

	// Set MLNode version with default if not defined
	if genState.MlnodeVersion != nil {
		k.SetMLNodeVersion(ctx, *genState.MlnodeVersion)
	} else {
		// Set default MLNode version
		k.SetMLNodeVersion(ctx, types.MLNodeVersion{CurrentVersion: "v3.0.8"})
	}

	// Set genesis only params from configuration
	genesisOnlyParams := genState.GenesisOnlyParams
	if len(genesisOnlyParams.GenesisGuardianAddresses) > 0 {
		k.LogInfo("Using configured genesis guardian addresses", types.System, "addresses", genesisOnlyParams.GenesisGuardianAddresses, "count", len(genesisOnlyParams.GenesisGuardianAddresses))
	} else {
		k.LogInfo("No genesis guardian addresses configured - genesis guardian enhancement will be disabled", types.System)
	}

	k.SetGenesisOnlyParams(ctx, &genesisOnlyParams)

	// Import participants provided in genesis
	for _, p := range genState.ParticipantList {
		err := k.SetParticipant(ctx, p)
		if err != nil {
			k.LogWarn("Error importing participant", types.System, "error", err, "participant", p)
		}
	}

	// this line is used by starport scaffolding # genesis/module/init
	importDevshardApprovedVersions(ctx, k, &genState)
	modelIDs := make([]string, 0, len(genState.ModelList)+1)
	for _, model := range genState.ModelList {
		modelIDs = append(modelIDs, model.Id)
	}
	if genState.Params.PocParams != nil && genState.Params.PocParams.ModelId != "" {
		modelIDs = append(modelIDs, genState.Params.PocParams.ModelId)
	}
	types.PrepareGenesisPocModels(&genState.Params, modelIDs)
	types.EnableGenesisPocV2(&genState.Params)
	if genState.Params.PocParams != nil {
		ids := make([]string, 0, len(genState.Params.PocParams.Models))
		for _, model := range genState.Params.PocParams.Models {
			if model != nil {
				ids = append(ids, model.ModelId)
			}
		}
		k.LogInfo("InitGenesis: PREFILL scheme blocks", types.PoC,
			"models", ids,
			"poc_v2_enabled", genState.Params.PocParams.PocV2Enabled,
			"confirmation_poc_v2_enabled", genState.Params.PocParams.ConfirmationPocV2Enabled,
		)
	}
	if err := k.SetParams(ctx, genState.Params); err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}
	if _, err := k.FreezePocStageRecipe(ctx, 0); err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}
	for _, elem := range genState.ModelList {
		// An exported genesis carries the stored proposer; keep it.
		if elem.ProposedBy == "genesis" {
			elem.ProposedBy = k.GetAuthority()
		} else if _, err := sdk.AccAddressFromBech32(elem.ProposedBy); err != nil {
			//nolint:forbidigo // genesis code
			panic(fmt.Sprintf("model %s: ProposedBy must be \"genesis\" or an address: %v", elem.Id, err))
		}
		k.SetModel(ctx, &elem)
	}

	// Set all bridge contract addresses from genesis
	if genState.Bridge != nil {
		for _, elem := range genState.Bridge.ContractAddresses {
			k.SetBridgeContractAddress(ctx, *elem)
		}

		// Set all bridge token metadata from genesis
		for _, elem := range genState.Bridge.TokenMetadata {
			if isIBCDenom(elem.ContractAddress) {
				if err := k.SetIBCTokenMetadata(ctx, elem.ChainId, elem.ContractAddress, *elem); err != nil {
					//nolint:forbidigo // genesis code
					panic(err)
				}
				continue
			}
			k.SetTokenMetadata(ctx, elem.ChainId, elem.ContractAddress, keeper.TokenMetadata{
				Name:     elem.Name,
				Symbol:   elem.Symbol,
				Decimals: uint8(elem.Decimals),
			})
		}

		// Set all bridge trade approved tokens from genesis
		for _, elem := range genState.Bridge.TradeApprovedTokens {
			setApproved := k.SetBridgeTradeApprovedToken
			if isIBCDenom(elem.ContractAddress) {
				setApproved = k.SetIBCTradeApprovedToken
			}
			if err := setApproved(ctx, *elem); err != nil {
				//nolint:forbidigo // genesis code
				panic(err)
			}
		}

		for _, elem := range genState.Bridge.PendingMintRefunds {
			if elem == nil {
				continue
			}
			if err := k.BridgeMintRefundsMap.Set(ctx, elem.RequestId, types.MsgRequestBridgeMint{
				Creator:            elem.Creator,
				Amount:             elem.Amount,
				DestinationAddress: elem.DestinationAddress,
				ChainId:            elem.ChainId,
			}); err != nil {
				//nolint:forbidigo // genesis code
				panic(err)
			}
		}

		seenKeyLinks := make(map[string]struct{}, len(genState.Bridge.KeyLinks))
		for i, elem := range genState.Bridge.KeyLinks {
			if elem == nil {
				//nolint:forbidigo // genesis code
				panic(fmt.Sprintf("bridge key link %d is nil", i))
			}
			owner, err := sdk.AccAddressFromBech32(elem.OwnerAddress)
			if err != nil || elem.OwnerAddress != owner.String() {
				//nolint:forbidigo // genesis code
				panic(fmt.Sprintf("bridge key link %d has a non-canonical owner address", i))
			}
			recipient, err := sdk.AccAddressFromBech32(elem.RecipientAddress)
			if err != nil || elem.RecipientAddress != recipient.String() {
				//nolint:forbidigo // genesis code
				panic(fmt.Sprintf("bridge key link %d has a non-canonical recipient address", i))
			}
			if _, exists := seenKeyLinks[elem.OwnerAddress]; exists {
				//nolint:forbidigo // genesis code
				panic(fmt.Sprintf("duplicate bridge key link for %s", elem.OwnerAddress))
			}
			if elem.Nonce == 0 {
				//nolint:forbidigo // genesis code
				panic(fmt.Sprintf("bridge key link %d has nonce 0", i))
			}
			seenKeyLinks[elem.OwnerAddress] = struct{}{}
			if err := k.BridgeKeyLinks.Set(ctx, elem.OwnerAddress, types.BridgeKeyLink{
				OwnerAddress:     owner.String(),
				RecipientAddress: recipient.String(),
				Nonce:            elem.Nonce,
			}); err != nil {
				//nolint:forbidigo // genesis code
				panic(err)
			}
		}

		for _, elem := range genState.Bridge.PendingWithdrawalRefunds {
			if elem == nil {
				continue
			}
			if err := k.BridgeWithdrawalRefundsMap.Set(ctx, elem.RequestId, types.MsgRequestBridgeWithdrawal{
				Creator:            elem.Creator,
				UserAddress:        elem.UserAddress,
				Amount:             elem.Amount,
				DestinationAddress: elem.DestinationAddress,
			}); err != nil {
				//nolint:forbidigo // genesis code
				panic(err)
			}
			if elem.ChainId == "" && elem.ContractAddress == "" {
				continue
			}
			if elem.ChainId == "" || elem.ContractAddress == "" {
				//nolint:forbidigo // genesis code
				panic("invalid pending withdrawal refund token reference in genesis")
			}
			if err := k.BridgeWithdrawalTokenRefsMap.Set(ctx, elem.RequestId, types.BridgeTokenReference{
				ChainId:         elem.ChainId,
				ContractAddress: elem.ContractAddress,
			}); err != nil {
				//nolint:forbidigo // genesis code
				panic(err)
			}
		}
	}

	// Observability: end of InitGenesis
	k.LogInfo("InitGenesis: completed", types.System)

}

func InitGenesisEpoch(ctx sdk.Context, k keeper.Keeper) {
	genesisEpoch := &types.Epoch{
		Index:               0,
		PocStartBlockHeight: 0,
	}
	k.SetEpoch(ctx, genesisEpoch)
	if err := k.SetEffectiveEpochIndex(ctx, genesisEpoch.Index); err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}

	InitGenesisEpochGroup(ctx, k, uint64(genesisEpoch.PocStartBlockHeight))
}

func InitGenesisEpochGroup(ctx sdk.Context, k keeper.Keeper, pocStartBlockHeight uint64) {
	// Observability: creating initial epoch group
	k.LogInfo("[InitGenesisEpoch]: creating epoch group", types.EpochGroup, "pocStartBlockHeight", pocStartBlockHeight)

	epochGroup, err := k.CreateEpochGroup(ctx, pocStartBlockHeight, 0)
	if err != nil {
		log.Panicf("[InitGenesisEpoch] CreateEpochGroup failed. err = %v", err)
	}
	err = epochGroup.CreateGroup(ctx)
	if err != nil {
		log.Panicf("[InitGenesisEpoch] epochGroup.CreateGroup failed. err = %v", err)
	}

	// Fetch staking validators for logging and member addition
	k.LogInfo("[InitGenesisEpoch]: retrieving staking validators", types.EpochGroup)

	stakingValidators, err := k.Staking.GetAllValidators(ctx)
	if err != nil {
		log.Panicf("[InitGenesisEpoch] Staking.GetAllValidators failed. err = %v", err)
	}

	k.LogInfo("[InitGenesisEpoch]: staking validators retrieved", types.EpochGroup, "count", len(stakingValidators))

	if len(stakingValidators) == 0 {
		k.LogWarn("[InitGenesisEpoch]: no staking validators found", types.EpochGroup)
	}

	// Log the operator addresses of all validators to be added
	{
		addresses := make([]string, len(stakingValidators))
		for i, v := range stakingValidators {
			addresses[i] = v.OperatorAddress
		}
		if len(addresses) > 0 {
			k.LogInfo("[InitGenesisEpoch]: validator addresses", types.EpochGroup, "addresses", addresses)
		}
	}

	for _, validator := range stakingValidators {
		member, err := epochgroup.NewEpochMemberFromStakingValidator(validator)
		if err != nil || member == nil {
			log.Panicf("[InitGenesisEpoch] NewEpochMemberFromStakingValidator failed. err = %v", err)
		}
		k.LogInfo("[InitGenesisEpoch]: adding member to epoch group", types.EpochGroup,
			"member.Address", member.Address,
			"member.Weight", member.Weight,
			"member.Pubkey", member.Pubkey,
			"member.SeedSignature", member.SeedSignature,
			"member.Reputation", member.Reputation,
			"member.Models", member.Models)

		err = epochGroup.AddMember(ctx, *member)
		if err != nil {
			log.Panicf("[InitGenesisEpoch] epochGroup.AddMember failed. err = %v", err)
		}
	}

	err = epochGroup.MarkUnchanged(ctx)
	if err != nil {
		log.Panicf("[InitGenesisEpoch] epochGroup.MarkUnchanged failed. err = %v", err)
	}
}

func InitHoldingAccounts(ctx sdk.Context, k keeper.Keeper, state types.GenesisState) {

	supplyDenom := state.GenesisOnlyParams.SupplyDenom
	denomMetadata, found := k.BankView.GetDenomMetaData(ctx, types.BaseCoin)
	if !found {
		//nolint:forbidigo // genesis code
		panic("BaseCoin denom not found")
	}

	err := LoadMetadataToSdk(denomMetadata)
	if err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}

	// Ensures creation if not already existing
	k.AccountKeeper.GetModuleAccount(ctx, types.PreProgrammedSaleAccName)
	k.AccountKeeper.GetModuleAccount(ctx, types.BridgeEscrowAccName)

	preProgrammedCoin := sdk.NormalizeCoin(sdk.NewInt64Coin(supplyDenom, state.GenesisOnlyParams.PreProgrammedSaleAmount))
	if err := k.BankKeeper.MintCoins(ctx, types.PreProgrammedSaleAccName, sdk.NewCoins(preProgrammedCoin), "pre_programmed_coin_init"); err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}
}

func LoadMetadataToSdk(metadata banktypes.Metadata) error {
	// NOTE: sdk.RegisterDenom stores the mapping in a process-global registry.
	// This function is called in two places:
	// 1. During genesis initialization (InitHoldingAccounts)
	// 2. During app startup (app.initializeDenomMetadata in app.go)
	//
	// When several tests initialise the app within the same "go test" process
	// the same denom (nicoin/icoin/…) can be registered more than once and the
	// second attempt returns an error.  In production this situation should be
	// considered fatal, therefore we gate the duplicate-tolerant behaviour
	// behind a flag that tests can enable explicitly.

	for _, denom := range metadata.DenomUnits {
		err := sdk.RegisterDenom(denom.Denom, math.LegacyNewDec(10).Power(uint64(denom.Exponent)))
		if err != nil {
			if IgnoreDuplicateDenomRegistration && strings.Contains(err.Error(), "already registered") {
				// Skip duplicate error in test runs.
				continue
			}
			return err
		}
	}

	if err := sdk.SetBaseDenom(metadata.Base); err != nil {
		if IgnoreDuplicateDenomRegistration && strings.Contains(err.Error(), "already registered") {
			return nil
		}
		return err
	}
	return nil
}

// ExportGenesis returns the module's exported genesis.
func ExportGenesis(ctx sdk.Context, k keeper.Keeper) *types.GenesisState {
	genesis := &types.GenesisState{}
	params, err := k.GetParams(ctx)
	if err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}
	genesis.Params = params

	genesisOnlyParams, found := k.GetGenesisOnlyParams(ctx)
	if found {
		genesis.GenesisOnlyParams = genesisOnlyParams
	}

	mlnodeVersion, found := k.GetMLNodeVersion(ctx)
	if found {
		genesis.MlnodeVersion = &mlnodeVersion
	}
	genesis.ModelList = getModels(&ctx, &k)
	genesis.DevshardApprovedVersions = getApprovedVersions(&ctx, &k)
	if genesis.Params.DevshardEscrowParams != nil {
		if len(genesis.DevshardApprovedVersions) == 0 {
			genesis.DevshardApprovedVersions = genesis.Params.DevshardEscrowParams.ApprovedVersions
		}
		genesis.Params.DevshardEscrowParams.ApprovedVersions = nil
	}
	// Export participants
	participants := k.GetAllParticipant(ctx)
	genesis.ParticipantList = participants

	// Export bridge data
	contractAddresses := k.GetAllBridgeContractAddresses(ctx)
	contractAddressPtrs := make([]*types.BridgeContractAddress, len(contractAddresses))
	for i := range contractAddresses {
		contractAddressPtrs[i] = &contractAddresses[i]
	}

	tokenMetadata := k.GetAllBridgeTokenMetadata(ctx)
	tokenMetadataPtrs := make([]*types.BridgeTokenMetadata, len(tokenMetadata))
	for i := range tokenMetadata {
		tokenMetadataPtrs[i] = &tokenMetadata[i]
	}

	tradeApprovedTokens := k.GetAllBridgeTradeApprovedTokens(ctx)
	tradeApprovedTokenPtrs := make([]*types.BridgeTokenReference, len(tradeApprovedTokens))
	for i := range tradeApprovedTokens {
		tradeApprovedTokenPtrs[i] = &tradeApprovedTokens[i]
	}

	pendingMintRefunds := k.GetAllBridgePendingMintRefunds(ctx)
	pendingMintRefundPtrs := make([]*types.BridgePendingMintRefund, len(pendingMintRefunds))
	for i := range pendingMintRefunds {
		pendingMintRefundPtrs[i] = &pendingMintRefunds[i]
	}

	pendingWithdrawalRefunds := k.GetAllBridgePendingWithdrawalRefunds(ctx)
	pendingWithdrawalRefundPtrs := make([]*types.BridgePendingWithdrawalRefund, len(pendingWithdrawalRefunds))
	for i := range pendingWithdrawalRefunds {
		pendingWithdrawalRefundPtrs[i] = &pendingWithdrawalRefunds[i]
	}

	keyLinks, err := k.GetAllBridgeKeyLinks(ctx)
	if err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}
	keyLinkPtrs := make([]*types.BridgeKeyLink, len(keyLinks))
	for i := range keyLinks {
		keyLinkPtrs[i] = &keyLinks[i]
	}

	genesis.Bridge = &types.Bridge{
		ContractAddresses:        contractAddressPtrs,
		TokenMetadata:            tokenMetadataPtrs,
		TradeApprovedTokens:      tradeApprovedTokenPtrs,
		PendingMintRefunds:       pendingMintRefundPtrs,
		PendingWithdrawalRefunds: pendingWithdrawalRefundPtrs,
		KeyLinks:                 keyLinkPtrs,
	}
	// this line is used by starport scaffolding # genesis/module/export

	return genesis
}

func importDevshardApprovedVersions(ctx sdk.Context, k keeper.Keeper, genState *types.GenesisState) {
	versions := genState.DevshardApprovedVersions
	if len(versions) == 0 && genState.Params.DevshardEscrowParams != nil {
		versions = genState.Params.DevshardEscrowParams.ApprovedVersions
	}
	if len(versions) > types.MaxDevshardApprovedVersions {
		//nolint:forbidigo // genesis code
		panic(fmt.Sprintf("devshard_approved_versions exceeds maximum of %d", types.MaxDevshardApprovedVersions))
	}
	if genState.Params.DevshardEscrowParams != nil {
		genState.Params.DevshardEscrowParams.ApprovedVersions = nil
	}
	for i, v := range versions {
		if v == nil {
			//nolint:forbidigo // genesis code
			panic(fmt.Sprintf("devshard_approved_versions[%d] cannot be null", i))
		}
		if err := v.Validate(); err != nil {
			//nolint:forbidigo // genesis code
			panic(err)
		}
		if err := k.SetApprovedVersion(ctx, *v); err != nil {
			//nolint:forbidigo // genesis code
			panic(err)
		}
	}
}

func getApprovedVersions(ctx *sdk.Context, k *keeper.Keeper) []*types.DevshardApprovedVersion {
	versions, err := k.GetApprovedVersions(ctx)
	if err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}
	out := make([]*types.DevshardApprovedVersion, 0, len(versions))
	for i := range versions {
		v := versions[i]
		out = append(out, &v)
	}
	return out
}

func getModels(ctx *sdk.Context, k *keeper.Keeper) []types.Model {
	models, err := k.GetGovernanceModels(ctx)
	if err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}
	models2, err := keeper.PointersToValues(models)
	if err != nil {
		//nolint:forbidigo // genesis code
		panic(err)
	}
	return models2
}

// isIBCDenom reports entries stored by the IBC setters: bridge addresses never contain '/'.
func isIBCDenom(addr string) bool {
	return strings.Contains(addr, "/")
}
