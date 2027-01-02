package inference

import (
	"context"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	authzkeeper "github.com/cosmos/cosmos-sdk/x/authz/keeper"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// silentBank accepts payments to accounts and cannot mint or move coins between modules.
type silentBank struct{ types.BookkeepingBankKeeper }

func (silentBank) LogSubAccountTransaction(context.Context, string, string, string, sdk.Coin, string) {
}

func (silentBank) SendCoinsFromModuleToAccount(context.Context, string, sdk.AccAddress, sdk.Coins, string) error {
	return nil
}

// epochFormer returns a function that forms the given epoch while the one before it is effective.
// Every epoch gets the groups and seeds that the fixture made for epochs 1 and 2, and no new rewards.
func epochFormer(t *testing.T, f formationRecoveryFixture) func(upcoming uint64) {
	t.Helper()
	k, ctx := f.keeper, f.ctx
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.BitcoinRewardParams.InitialEpochReward = 0
	params.TokenomicsParams.WorkVestingPeriod = 0
	params.TokenomicsParams.RewardVestingPeriod = 0
	require.NoError(t, k.SetParams(ctx, params))
	f.module.keeper.BankKeeper = silentBank{}
	var groups [2][]types.EpochGroupData
	var seeds [2][]types.RandomSeed
	for i := range groups {
		for _, modelID := range []string{"", f.modelID} {
			if group, found := k.GetEpochGroupData(ctx, uint64(i+1), modelID); found {
				groups[i] = append(groups[i], group)
			}
		}
		for _, host := range []string{f.veteran, f.delegator, f.newcomer} {
			if seed, found := k.GetRandomSeed(ctx, uint64(i+1), host); found {
				seeds[i] = append(seeds[i], seed)
			}
		}
	}
	return func(upcoming uint64) {
		for i := range groups {
			epoch := types.Epoch{Index: upcoming - 1 + uint64(i), PocStartBlockHeight: int64(100 * (i + 1))}
			require.NoError(t, k.SetEpoch(ctx, &epoch))
			for _, group := range groups[i] {
				group.EpochIndex = epoch.Index
				k.SetEpochGroupData(ctx, group)
			}
			for _, seed := range seeds[i] {
				seed.EpochIndex = epoch.Index
				require.NoError(t, k.SetRandomSeed(ctx, seed))
			}
		}
		require.NoError(t, k.SetEffectiveEpochIndex(ctx, upcoming-1))
		f.addFreshPoC(t, 100)
		require.NoError(t, f.module.onEndOfPoCValidationStage(ctx, 250, 1000))
		_, formed := k.GetActiveParticipants(ctx, upcoming)
		require.True(t, formed)
	}
}

// Test flow:
//  1. A host of epoch 3 has not claimed its rewards yet and is not selected for epoch 4. Epoch 4 is effective.
//  2. Form epoch 5. The switch to it comes later, so epoch 4 is still effective.
//  3. Check that the host still has the three rights that the chain gives to the epoch before the effective one.
func TestEpochFormation_KeepsHostsOfPreviousEpochUntilSwitch(t *testing.T) {
	f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 0, 10)
	k, ctx := f.keeper, f.ctx
	host := sdk.AccAddress("departed-host-------")
	warmKey := sdk.AccAddress("warm-key------------")
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(uint64(3), host)))
	require.NoError(t, k.SetSettleAmount(ctx, types.SettleAmount{Participant: host.String(), EpochIndex: 3, RewardCoins: 7}))

	epochFormer(t, f)(5)

	t.Run("claims its rewards", func(t *testing.T) {
		k.BankKeeper = silentBank{}
		claim, err := keeper.NewMsgServerImpl(k).ClaimRewards(ctx.WithBlockHeight(300), &types.MsgClaimRewards{Creator: host.String(), EpochIndex: 3})
		require.NoError(t, err)
		require.Equal(t, uint64(7), claim.Amount, claim.Result)
	})
	t.Run("passes the permission check of the bridge", func(t *testing.T) {
		require.NoError(t, k.RequireActiveOrPreviousActiveParticipant(ctx, host))
	})
	t.Run("gets its new warm key into the log", func(t *testing.T) {
		grant, err := authz.NewGrant(ctx.BlockTime(), authz.NewGenericAuthorization(types.WarmKeyGrantMarkerTypeURL), nil)
		require.NoError(t, err)
		require.NoError(t, k.WarmKeyGrantHookHandlers().AfterGrantSaved(ctx, authzkeeper.GrantSavedEvent{
			Granter: host, Grantee: warmKey, MsgTypeURL: types.WarmKeyGrantMarkerTypeURL, Current: grant,
		}))
		entries, err := k.WarmKeyLogEntries(ctx, host)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, warmKey.String(), entries[0].Grantee)
	})
}

// Test flow:
//  1. Start from the epochs stored on a new chain, or on a running chain after the upgrade.
//  2. Form four epochs in a row.
//  3. Check after each one that only the upcoming, the effective and the previous epoch are stored.
func TestEpochFormation_ClearsHostsOfOlderEpochs(t *testing.T) {
	for name, stored := range map[string][]uint64{
		"new chain":     {1},
		"running chain": {9, 10},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 0, 20)
			for _, epoch := range stored {
				require.NoError(t, f.keeper.ActiveParticipantsSet.Set(f.ctx, collections.Join(epoch, sdk.AccAddress("host----------------"))))
			}
			form := epochFormer(t, f)
			for upcoming := stored[len(stored)-1] + 1; upcoming <= stored[len(stored)-1]+4; upcoming++ {
				form(upcoming)

				var want []uint64
				for epoch := max(stored[0]+2, upcoming) - 2; epoch <= upcoming; epoch++ {
					want = append(want, epoch)
				}
				var got []uint64
				require.NoError(t, f.keeper.ActiveParticipantsSet.Walk(f.ctx, nil, func(key collections.Pair[uint64, sdk.AccAddress]) (bool, error) {
					if len(got) == 0 || got[len(got)-1] != key.K1() {
						got = append(got, key.K1())
					}
					return false, nil
				}))
				require.Equal(t, want, got)
			}
		})
	}
}
