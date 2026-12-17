package keeper_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/cosmos/cosmos-sdk/x/group"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	dcrdsecp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	kt "github.com/productscience/inference/testutil/keeper"
	coefficient "github.com/productscience/inference/x/inference/coefficients"
	"github.com/productscience/inference/x/inference/epochgroup"
	"github.com/productscience/inference/x/inference/keeper"
	inference "github.com/productscience/inference/x/inference/module"
	"github.com/productscience/inference/x/inference/types"
)

func TestSettlementInvalidatingAllHostsKeepsEpochFormation(t *testing.T) {
	for _, initial := range []string{"model-a", "model-z"} {
		for _, scenario := range []string{"incumbent-poc", "newcomer-poc", "no-poc"} {
			t.Run(initial+"/"+scenario, func(t *testing.T) {
				runSettlementEpochFormation(t, scenario, initial)
			})
		}
	}
}

func runSettlementEpochFormation(t *testing.T, scenario, initial string) {
	const model = "model-a"
	k, ctx, m, gk := kt.InferenceKeeperWithGroupKeeper(t)
	ctx = ctx.WithBlockHeight(125).WithBlockTime(time.Unix(1_700_000_000, 0))
	hdr := ctx.HeaderInfo()
	hdr.AppHash = bytes.Repeat([]byte{27}, 32)
	ctx = ctx.WithHeaderInfo(hdr)
	ms := keeper.NewMsgServerImpl(k)
	anyArg := gomock.Any()

	m.BankKeeper.EXPECT().SendCoinsFromAccountToModule(anyArg, anyArg, anyArg, anyArg, anyArg).Return(nil).AnyTimes()
	m.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(anyArg, anyArg, anyArg, anyArg, anyArg).Return(nil).AnyTimes()
	m.BankKeeper.EXPECT().LogSubAccountTransaction(anyArg, anyArg, anyArg, anyArg, anyArg, anyArg).AnyTimes()
	m.BankKeeper.EXPECT().MintCoins(anyArg, anyArg, anyArg, anyArg).Return(nil).AnyTimes()
	m.BankKeeper.EXPECT().SendCoinsFromModuleToModule(anyArg, anyArg, anyArg, anyArg, anyArg).Return(nil).AnyTimes()
	m.CollateralKeeper.EXPECT().Slash(anyArg, anyArg, anyArg, anyArg, anyArg).Return(sdk.Coin{}, nil).AnyTimes()
	m.CollateralKeeper.EXPECT().AdvanceEpoch(anyArg, anyArg).Return(nil).AnyTimes()
	m.CollateralKeeper.EXPECT().GetCollateral(anyArg, anyArg).Return(sdk.Coin{}, false).AnyTimes()
	m.StreamVestingKeeper.EXPECT().AdvanceEpoch(anyArg, anyArg).Return(nil).AnyTimes()
	accounts := map[string]sdk.AccountI{}
	m.AccountKeeper.EXPECT().GetAccount(anyArg, anyArg).DoAndReturn(
		func(_ context.Context, a sdk.AccAddress) sdk.AccountI { return accounts[a.String()] }).AnyTimes()
	m.AuthzKeeper.EXPECT().GranterGrants(anyArg, anyArg).Return(&authz.QueryGranterGrantsResponse{}, nil).AnyTimes()
	var validators []stakingkeeper.ComputeResult
	m.StakingKeeper.EXPECT().SetComputeValidators(anyArg, anyArg, anyArg).DoAndReturn(
		func(_ context.Context, v []stakingkeeper.ComputeResult, _ bool) ([]stakingtypes.Validator, error) {
			validators = v
			return nil, nil
		}).AnyTimes()
	am := inference.NewAppModule(nil, k, m.AccountKeeper, nil, nil, m.CollateralKeeper)

	params := types.DefaultParams()
	params.PocParams.PocV2Enabled = true
	params.PocParams.Models[0].ModelId = model
	params.DelegationParams.InitialModelId = initial
	params.CollateralParams.GracePeriodEndEpoch = 2
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))
	require.NoError(t, k.SetEpoch(ctx, &types.Epoch{Index: 1, PocStartBlockHeight: 100}))
	md := &types.Model{Id: model, ProposedBy: "genesis"}
	k.SetModel(ctx, md)
	eg, err := k.CreateEpochGroup(ctx, 100, 1)
	require.NoError(t, err)
	require.NoError(t, eg.CreateGroup(ctx))
	sub, err := eg.CreateSubGroup(ctx, md)
	require.NoError(t, err)
	frozen, err := coefficient.Freeze(params.PocParams)
	require.NoError(t, err)
	for _, sc := range frozen.Scales {
		sc.EffectiveCoefficient = &types.Decimal{Value: 1}
		sc.WeightScaleFactor = &types.Decimal{Value: 1}
	}
	eg.GroupData.DynamicCoefficientParams = frozen.Params
	eg.GroupData.ConfirmationWeightScales = frozen.Scales
	k.SetEpochGroupData(ctx, *eg.GroupData)

	newAccount := func(seed byte) (string, *dcrdsecp.PrivateKey) {
		pk := dcrdsecp.PrivKeyFromBytes(bytes.Repeat([]byte{seed}, 32))
		addr := cosmosAddressFromDcrdKey(pk)
		accounts[addr.String()] = authtypes.NewBaseAccount(addr, &secp256k1.PubKey{Key: pk.PubKey().SerializeCompressed()}, 0, 0)
		return addr.String(), pk
	}

	active := types.ActiveParticipants{EpochId: 1, EpochGroupId: eg.GroupData.EpochGroupId, PocStartBlockHeight: 100}
	keys := map[string]*dcrdsecp.PrivateKey{}
	var hosts []string
	for i := 1; i <= 3; i++ {
		a, pk := newAccount(byte(i))
		keys[a] = pk
		hosts = append(hosts, a)
		val := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{byte(i)}, 32))
		node := fmt.Sprintf("node-%d", i)
		seed := &types.RandomSeed{Participant: a, EpochIndex: 1, Signature: "seed-" + a}
		require.NoError(t, k.SetRandomSeed(ctx, *seed))
		require.NoError(t, k.SetHardwareNodes(ctx, &types.HardwareNodes{Participant: a, HardwareNodes: []*types.HardwareNode{{LocalId: node, Models: []string{model}}}}))
		require.NoError(t, k.SetParticipant(ctx, types.Participant{Address: a, Index: a, ValidatorKey: val, Status: types.ParticipantStatus_ACTIVE, CurrentEpochStats: types.NewCurrentEpochStats()}))
		ap := &types.ActiveParticipant{
			Index: a, ValidatorKey: val, Weight: 100, Seed: seed, Models: []string{model},
			MlNodes:      []*types.ModelMLNodes{{MlNodes: []*types.MLNodeInfo{{NodeId: node, PocWeight: 100}}}},
			VotingPowers: []*types.ModelVotingPower{{ModelId: model, VotingPower: 100}},
		}
		active.Participants = append(active.Participants, ap)
		require.NoError(t, eg.AddMember(ctx, epochgroup.NewEpochMemberFromActiveParticipant(ap, 1, 100)))
	}
	require.NoError(t, eg.MarkUnchanged(ctx))
	require.NoError(t, k.SetActiveParticipants(ctx, active))

	createEscrow := func() types.DevshardEscrow {
		cc, write := ctx.CacheContext()
		out, err := ms.CreateDevshardEscrow(cc, &types.MsgCreateDevshardEscrow{
			Creator: sdk.AccAddress(bytes.Repeat([]byte{51}, 20)).String(),
			Amount:  types.DefaultDevshardEscrowMinAmount,
			ModelId: model,
		})
		require.NoError(t, err)
		write()
		e, found := k.GetDevshardEscrow(ctx, out.EscrowId)
		require.True(t, found)
		return e
	}
	settle := func(e types.DevshardEscrow, invalid map[string]bool) error {
		var stats []*types.DevshardSettlementHostStats
		var sigs []*dcrdsecp.PrivateKey
		for i, a := range e.Slots {
			sigs = append(sigs, keys[a])
			stat := &types.DevshardSettlementHostStats{SlotId: uint32(i), Cost: 10}
			if invalid[a] {
				stat.Invalid = 20
			}
			stats = append(stats, stat)
		}
		nonce := uint64(len(e.Slots) * 20)
		msg := buildSettlementTestDataWithNonce(t, e, sigs, stats, e.CreateDevshardFee+nonce*e.FeePerNonce, nonce)
		cc, write := ctx.CacheContext()
		if _, err := ms.SettleDevshardEscrow(cc, msg); err != nil {
			return err
		}
		write()
		return nil
	}
	status := func(a string) types.ParticipantStatus {
		p, found := k.GetParticipant(ctx, a)
		require.True(t, found)
		return p.Status
	}

	first, second := createEscrow(), createEscrow()
	require.NoError(t, settle(first, map[string]bool{hosts[0]: true, hosts[1]: true}))
	require.NoError(t, settle(second, map[string]bool{hosts[2]: true}))
	for _, e := range []types.DevshardEscrow{first, second} {
		stored, found := k.GetDevshardEscrow(ctx, e.Id)
		require.True(t, found)
		require.True(t, stored.Settled)
	}
	require.Equal(t, types.ParticipantStatus_INVALID, status(hosts[0]))
	require.Equal(t, types.ParticipantStatus_INVALID, status(hosts[1]))
	require.Equal(t, types.ParticipantStatus_ACTIVE, status(hosts[2]))
	for _, g := range []*epochgroup.EpochGroup{eg, sub} {
		rows, err := g.GetGroupMembers(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, hosts[2], rows[0].Member.Address)
		info, err := gk.GroupInfo(ctx, &group.QueryGroupInfoRequest{GroupId: g.GroupData.EpochGroupId})
		require.NoError(t, err)
		require.Equal(t, "100", info.Info.TotalWeight)
	}

	candidate, candidateNode := hosts[2], "node-3"
	if scenario == "newcomer-poc" {
		candidate, _ = newAccount(25)
		candidateNode = "new"
		require.NoError(t, k.SetParticipant(ctx, types.Participant{Address: candidate, Index: candidate, ValidatorKey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{25}, 32)), Status: types.ParticipantStatus_ACTIVE, CurrentEpochStats: types.NewCurrentEpochStats()}))
		require.NoError(t, k.SetHardwareNodes(ctx, &types.HardwareNodes{Participant: candidate, HardwareNodes: []*types.HardwareNode{{LocalId: candidateNode, Models: []string{model}}}}))
	}

	for h := int64(125); h <= 160; h++ {
		ctx = ctx.WithBlockHeight(h).WithBlockTime(ctx.BlockTime().Add(5 * time.Second))
		if h == 145 && scenario != "no-poc" {
			require.NoError(t, k.SetRandomSeed(ctx, types.RandomSeed{Participant: candidate, EpochIndex: 2, Signature: "seed2-" + candidate}))
			require.NoError(t, k.SetPoCV2StoreCommit(ctx, types.PoCV2StoreCommit{ParticipantAddress: candidate, PocStageStartBlockHeight: 140, Count: 100, ModelId: model}))
			require.NoError(t, k.SetMLNodeWeightDistribution(ctx, types.MLNodeWeightDistribution{ParticipantAddress: candidate, PocStageStartBlockHeight: 140, ModelId: model, Weights: []*types.MLNodeWeight{{NodeId: candidateNode, Weight: 100}}}))
		}
		if h == 153 {
			snapshot, found, err := k.GetPoCValidationSnapshot(ctx, 140)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, int64(100), snapshot.TotalNetworkWeight)
			if scenario != "no-poc" {
				_, err = ms.SubmitPocValidationsV2(ctx, &types.MsgSubmitPocValidationsV2{
					Creator: hosts[2], PocStageStartBlockHeight: 140,
					Validations: []*types.PoCValidationEntryV2{{ParticipantAddress: candidate, ModelId: model, ValidatedWeight: 100}},
				})
				require.NoError(t, err)
			}
		}
		require.NoError(t, am.EndBlock(ctx), "height %d", h)
	}
	idx, found := k.GetEffectiveEpochIndex(ctx)
	require.True(t, found)
	require.Equal(t, uint64(2), idx)
	next, found := k.GetActiveParticipants(ctx, 2)
	require.True(t, found)
	require.Len(t, next.Participants, 1)
	require.Equal(t, hosts[2], next.Participants[0].Index)
	require.Len(t, validators, 1)
}
