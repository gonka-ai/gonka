package keeper_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	dcrdsecp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// captureSDKLogger records keeper Info/Warn lines after Logger().With(...).
type captureSDKLogger struct {
	infos *[]string
	warns *[]string
}

func (c captureSDKLogger) Info(msg string, _ ...any) { *c.infos = append(*c.infos, msg) }
func (c captureSDKLogger) Warn(msg string, _ ...any) { *c.warns = append(*c.warns, msg) }
func (c captureSDKLogger) Error(string, ...any)      {}
func (c captureSDKLogger) Debug(string, ...any)      {}
func (c captureSDKLogger) InfoContext(_ context.Context, msg string, kv ...any) {
	c.Info(msg, kv...)
}
func (c captureSDKLogger) WarnContext(_ context.Context, msg string, kv ...any) {
	c.Warn(msg, kv...)
}
func (c captureSDKLogger) ErrorContext(context.Context, string, ...any) {}
func (c captureSDKLogger) DebugContext(context.Context, string, ...any) {}
func (c captureSDKLogger) With(...any) log.Logger                       { return c }
func (c captureSDKLogger) Impl() any                                    { return nil }

func setParticipantForDevshardTest(t *testing.T, k keeper.Keeper, ctx sdk.Context, addr string) {
	t.Helper()
	err := k.SetParticipant(ctx, types.Participant{
		Index:             addr,
		Address:           addr,
		Status:            types.ParticipantStatus_ACTIVE,
		CurrentEpochStats: types.NewCurrentEpochStats(),
	})
	require.NoError(t, err)
}

func setActiveParticipantsForDevshardTest(t *testing.T, k keeper.Keeper, ctx sdk.Context, epoch uint64, addrs ...string) {
	t.Helper()
	participants := make([]*types.ActiveParticipant, 0, len(addrs))
	for _, addr := range addrs {
		participants = append(participants, &types.ActiveParticipant{Index: addr})
	}
	require.NoError(t, k.SetActiveParticipants(ctx, types.ActiveParticipants{
		EpochId:      epoch,
		Participants: participants,
	}))
}

func enableApplySampledPassCount(t *testing.T, k keeper.Keeper, ctx context.Context) {
	t.Helper()
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.DevshardEscrowParams.ApplySampledPassCount = true
	require.NoError(t, k.SetParams(ctx, params))
}

func TestSettleDevshardEscrow_FeesSplitBySlotCount(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keyH1, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)
	keyH2, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)
	keyH3, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)

	addrH1 := cosmosAddressFromDcrdKey(keyH1).String()
	addrH2 := cosmosAddressFromDcrdKey(keyH2).String()
	addrH3 := cosmosAddressFromDcrdKey(keyH3).String()
	setParticipantForDevshardTest(t, k, ctx, addrH1)
	setParticipantForDevshardTest(t, k, ctx, addrH2)
	setParticipantForDevshardTest(t, k, ctx, addrH3)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, addrH1, addrH2, addrH3)

	initialAmount := uint64(1_000)
	fees := uint64(403)
	expectedUserRefund := initialAmount - fees

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x11
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     initialAmount,
		Slots:      []string{addrH1, addrH1, addrH2, addrH3},
		EpochIndex: 5,
		Settled:    false,
	}
	_, err = k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	hostStats := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Cost: 0, RequiredValidations: 10, CompletedValidations: 9},
		{SlotId: 1, Cost: 0, RequiredValidations: 10, CompletedValidations: 9},
		{SlotId: 2, Cost: 0, RequiredValidations: 10, CompletedValidations: 9},
		{SlotId: 3, Cost: 0, RequiredValidations: 10, CompletedValidations: 9},
	}
	msg := buildSettlementTestData(t, escrow, []*dcrdsecp.PrivateKey{keyH1, keyH1, keyH2, keyH3}, hostStats, fees)

	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		DoAndReturn(func(_ context.Context, _ string, _ sdk.AccAddress, coins sdk.Coins, _ string) error {
			require.Len(t, coins, 1)
			require.Equal(t, expectedUserRefund, coins[0].Amount.Uint64())
			return nil
		})

	mocks.BankKeeper.EXPECT().
		LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()

	resp, err := ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
	require.NotNil(t, resp)

	participantH1, found := k.GetParticipant(ctx, addrH1)
	require.True(t, found)
	participantH2, found := k.GetParticipant(ctx, addrH2)
	require.True(t, found)
	participantH3, found := k.GetParticipant(ctx, addrH3)
	require.True(t, found)

	// H1 owns two out of four slots, so it receives 2/4 of total fees = 200.
	// H2 and H3 each own one out of four slots, so they receive 1/4 of total fees = 100.
	// Remainder fees are distributed 1 coin per slot, starting from the first slot.
	require.Equal(t, int64(202), participantH1.CoinBalance)
	require.Equal(t, int64(101), participantH2.CoinBalance)
	require.Equal(t, int64(100), participantH3.CoinBalance)
	require.Equal(t, uint64(202), participantH1.CurrentEpochStats.EarnedCoins)
	require.Equal(t, uint64(101), participantH2.CurrentEpochStats.EarnedCoins)
	require.Equal(t, uint64(100), participantH3.CurrentEpochStats.EarnedCoins)
}

func TestSettleDevshardEscrow_HappyPath(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys := make([]*dcrdsecp.PrivateKey, int(types.DefaultDevshardGroupSize))
	slots := make([]string, int(types.DefaultDevshardGroupSize))
	for i := 0; i < int(types.DefaultDevshardGroupSize); i++ {
		key, err := dcrdsecp.GeneratePrivateKey()
		require.NoError(t, err)
		keys[i] = key
		slots[i] = cosmosAddressFromDcrdKey(key).String()
		setParticipantForDevshardTest(t, k, ctx, slots[i])
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, slots...)

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xAA
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     7_000_000_000,
		Slots:      slots,
		EpochIndex: 5,
		Settled:    false,
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	costPerSlot := uint64(100_000_000) // 0.1 GNK per slot
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), costPerSlot)
	fees := uint64(200_000_000)
	msg := buildSettlementTestData(t, escrow, keys, hostStats, fees)

	// Expect refund to creator
	// Refund is reduced by fees; exact amount is verified in mock callback.
	expectedRefund := escrow.Amount - uint64(types.DefaultDevshardGroupSize)*100_000_000 - fees
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		DoAndReturn(func(_ context.Context, _ string, _ sdk.AccAddress, coins sdk.Coins, _ string) error {
			require.Len(t, coins, 1)
			require.Equal(t, expectedRefund, coins[0].Amount.Uint64())
			return nil
		})
	mocks.BankKeeper.EXPECT().
		LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()

	resp, err := ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
	require.NotNil(t, resp)

	// Verify escrow is settled
	settled, found := k.GetDevshardEscrow(ctx, 1)
	require.True(t, found)
	require.True(t, settled.Settled)

	for _, addr := range slots {
		participant, found := k.GetParticipant(ctx, addr)
		require.True(t, found)
		require.Equal(t, int64(costPerSlot)+int64(fees/uint64(types.DefaultDevshardGroupSize)), participant.CoinBalance)
		require.Equal(t, costPerSlot+fees/uint64(types.DefaultDevshardGroupSize), participant.CurrentEpochStats.EarnedCoins)
	}
}

func TestSettleDevshardEscrow_WarmKeyGrantLookup(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	blockTime := time.Unix(1_000, 0).UTC()
	ctx = ctx.WithBlockTime(blockTime)

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	for _, addr := range slots {
		setParticipantForDevshardTest(t, k, ctx, addr)
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, slots...)

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xAA
	escrow := types.DevshardEscrow{
		Id: 1, Creator: creator.String(), Amount: 7_000_000_000, Slots: slots, EpochIndex: 5,
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	quorum := keeper.DevshardQuorumFor(len(slots))
	warmKeys, warmAddrs := generateDevshardKeys(t, 1)
	keys[quorum-1] = warmKeys[0]
	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(len(slots), 100_000_000), 0)
	req := &authz.QueryGrantsRequest{
		Granter: slots[quorum-1], Grantee: warmAddrs[0], MsgTypeUrl: types.WarmKeyGrantMarkerTypeURL,
	}

	allSignatures := msg.Signatures
	msg.Signatures = allSignatures[:quorum]
	mocks.AuthzKeeper.EXPECT().Grants(gomock.Any(), req).Return(nil, authz.ErrNoAuthorizationFound.Wrap("marker grant missing"))
	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.ErrorContains(t, err, "insufficient quorum")

	mocks.AuthzKeeper.EXPECT().Grants(gomock.Any(), req).Return(&authz.QueryGrantsResponse{}, nil)
	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.ErrorContains(t, err, "insufficient quorum")

	expired := blockTime.Add(-time.Second)
	mocks.AuthzKeeper.EXPECT().Grants(gomock.Any(), req).Return(&authz.QueryGrantsResponse{
		Grants: []*authz.Grant{{Expiration: &expired}},
	}, nil)
	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.ErrorContains(t, err, "insufficient quorum")

	boundaryGrant := &authz.QueryGrantsResponse{
		Grants: []*authz.Grant{{Expiration: &blockTime}},
	}
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), "devshard_escrow_refund").
		Return(nil).Times(2)
	mocks.BankKeeper.EXPECT().
		LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	t.Run("grant expiring at block time supplies the quorum vote", func(t *testing.T) {
		boundaryCtx, _ := ctx.CacheContext()
		mocks.AuthzKeeper.EXPECT().Grants(gomock.Any(), req).Return(boundaryGrant, nil)
		_, err := ms.SettleDevshardEscrow(boundaryCtx, msg)
		require.NoError(t, err)
	})

	msg.Signatures = allSignatures
	last := len(msg.Signatures) - 1
	msg.Signatures[quorum-1], msg.Signatures[last] = msg.Signatures[last], msg.Signatures[quorum-1]
	lookupErr := errors.New("authz lookup failed")
	mocks.AuthzKeeper.EXPECT().Grants(gomock.Any(), req).Return(nil, lookupErr)
	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.ErrorIs(t, err, lookupErr)
	stored, found := k.GetDevshardEscrow(ctx, escrow.Id)
	require.True(t, found)
	require.False(t, stored.Settled)

	mocks.AuthzKeeper.EXPECT().Grants(gomock.Any(), req).Return(boundaryGrant, nil)
	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
	stored, found = k.GetDevshardEscrow(ctx, escrow.Id)
	require.True(t, found)
	require.True(t, stored.Settled)
}

func TestSettleDevshardEscrow_AlreadySettled(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xBB
	escrow := types.DevshardEscrow{
		Id:      1,
		Creator: creator.String(),
		Settled: true,
		Slots:   make([]string, int(types.DefaultDevshardGroupSize)),
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	_, err = ms.SettleDevshardEscrow(ctx, &types.MsgSettleDevshardEscrow{
		Settler:  creator.String(),
		EscrowId: 1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "already settled")
}

func TestSettleDevshardEscrow_WrongSettler(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xCC
	wrongSettler := sdk.AccAddress(make([]byte, 20))
	wrongSettler[0] = 0xDD
	escrow := types.DevshardEscrow{
		Id:      1,
		Creator: creator.String(),
		Slots:   make([]string, int(types.DefaultDevshardGroupSize)),
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	_, err = ms.SettleDevshardEscrow(ctx, &types.MsgSettleDevshardEscrow{
		Settler:  wrongSettler.String(),
		EscrowId: 1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "not the escrow creator")
}

func TestSettleDevshardEscrow_ZeroCostSettlement(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys := make([]*dcrdsecp.PrivateKey, int(types.DefaultDevshardGroupSize))
	slots := make([]string, int(types.DefaultDevshardGroupSize))
	for i := 0; i < int(types.DefaultDevshardGroupSize); i++ {
		key, err := dcrdsecp.GeneratePrivateKey()
		require.NoError(t, err)
		keys[i] = key
		slots[i] = cosmosAddressFromDcrdKey(key).String()
		setParticipantForDevshardTest(t, k, ctx, slots[i])
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, slots...)

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xBB
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     7_000_000_000,
		Slots:      slots,
		EpochIndex: 5,
		Settled:    false,
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 0) // all costs = 0
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	// No validator payments expected (all costs are 0)
	// Full amount refunded to creator
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		Return(nil)

	resp, err := ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
	require.NotNil(t, resp)

	settled, found := k.GetDevshardEscrow(ctx, 1)
	require.True(t, found)
	require.True(t, settled.Settled)
}

func TestSettleDevshardEscrow_AggregatesParticipantStats(t *testing.T) {
	// Old payload (no validated/finished). Invalid is 0 so sampled=0 does not
	// trip SPRT slashing; derived still differs (assigned-missed).
	tests := []struct {
		name             string
		setDerivedPolicy bool
		setSampledPolicy bool
		applySampled     bool
		wantH1Validated  uint64
		wantH2Validated  uint64
	}{
		{
			name:            "missing policy is DERIVED and credits assigned-missed-invalid even if flag off",
			wantH1Validated: 9,
			wantH2Validated: 7,
		},
		{
			name:             "DERIVED version ignores apply_sampled and credits assigned-missed-invalid",
			setDerivedPolicy: true,
			applySampled:     true,
			wantH1Validated:  9,
			wantH2Validated:  7,
		},
		{
			name:             "SAMPLED version with flag off keeps derived punishment",
			setSampledPolicy: true,
			wantH1Validated:  9,
			wantH2Validated:  7,
		},
		{
			name:             "SAMPLED version with flag on credits sampled (0 on omitted validated)",
			setSampledPolicy: true,
			applySampled:     true,
			wantH1Validated:  0,
			wantH2Validated:  0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			k, ms, ctx, mocks := setupDevshardEscrowTest(t)
			sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

			keyH1, err := dcrdsecp.GeneratePrivateKey()
			require.NoError(t, err)
			keyH2, err := dcrdsecp.GeneratePrivateKey()
			require.NoError(t, err)

			addrH1 := cosmosAddressFromDcrdKey(keyH1).String()
			addrH2 := cosmosAddressFromDcrdKey(keyH2).String()
			setParticipantForDevshardTest(t, k, ctx, addrH1)
			setParticipantForDevshardTest(t, k, ctx, addrH2)
			require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
			setActiveParticipantsForDevshardTest(t, k, ctx, 5, addrH1, addrH2)
			if tc.applySampled {
				enableApplySampledPassCount(t, k, ctx)
			}
			if tc.setDerivedPolicy {
				require.NoError(t, k.SetVersionPolicy(ctx, types.DevshardVersionPolicy{
					Name:      "dev",
					PassCount: types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED,
				}))
			}
			if tc.setSampledPolicy {
				require.NoError(t, k.SetVersionPolicy(ctx, types.DevshardVersionPolicy{
					Name:      "dev",
					PassCount: types.DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED,
				}))
			}

			creator := sdk.AccAddress(make([]byte, 20))
			creator[0] = 0x21
			escrow := types.DevshardEscrow{
				Id:         1,
				Creator:    creator.String(),
				Amount:     5_000,
				Slots:      []string{addrH1, addrH1, addrH2, addrH2},
				EpochIndex: 5,
				Settled:    false,
			}
			_, err = k.StoreDevshardEscrow(ctx, &escrow, 1)
			require.NoError(t, err)

			hostStats := []*types.DevshardSettlementHostStats{
				{SlotId: 0, Missed: 1, Invalid: 0, Cost: 10},
				{SlotId: 1, Missed: 0, Invalid: 0, Cost: 20},
				{SlotId: 2, Missed: 2, Invalid: 0, Cost: 30},
				{SlotId: 3, Missed: 1, Invalid: 0, Cost: 40},
			}
			msg := buildSettlementTestDataWithNonce(t, escrow, []*dcrdsecp.PrivateKey{keyH1, keyH1, keyH2, keyH2}, hostStats, 8, 20)

			mocks.BankKeeper.EXPECT().
				SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
				Return(nil)
			mocks.BankKeeper.EXPECT().
				LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				AnyTimes()

			_, err = ms.SettleDevshardEscrow(ctx, msg)
			require.NoError(t, err)

			// assignedPerSlot = 20 / 4 = 5
			// H1: completed = (5-1) + (5-0) = 9, derived = 9
			participantH1, found := k.GetParticipant(ctx, addrH1)
			require.True(t, found)
			require.Equal(t, uint64(9), participantH1.CurrentEpochStats.InferenceCount)
			require.Equal(t, uint64(1), participantH1.CurrentEpochStats.MissedRequests)
			require.Equal(t, uint64(0), participantH1.CurrentEpochStats.InvalidatedInferences)
			require.Equal(t, tc.wantH1Validated, participantH1.CurrentEpochStats.ValidatedInferences)

			// H2: completed = (5-2) + (5-1) = 7, derived = 7
			participantH2, found := k.GetParticipant(ctx, addrH2)
			require.True(t, found)
			require.Equal(t, uint64(7), participantH2.CurrentEpochStats.InferenceCount)
			require.Equal(t, uint64(3), participantH2.CurrentEpochStats.MissedRequests)
			require.Equal(t, uint64(0), participantH2.CurrentEpochStats.InvalidatedInferences)
			require.Equal(t, tc.wantH2Validated, participantH2.CurrentEpochStats.ValidatedInferences)
		})
	}
}

func TestSettleDevshardEscrow_PassCountWiring(t *testing.T) {
	// nonce 20 / 4 slots → assigned 5. finished=5, validated=10, rate 10%
	// cap = 2*5*1000/10000+2 = 3 → sampled 3/slot; derived = 5/slot.
	const wantSampled, wantDerived = 6, 10
	tests := []struct {
		name           string
		stampDerived   bool
		putOmitted     bool
		applySampled   bool
		wantValidated  uint64
		wantSampledLog bool
	}{
		{
			name:          "upgrade-stamped DERIVED with flag off credits assigned-missed-invalid and does not log",
			stampDerived:  true,
			wantValidated: wantDerived,
		},
		{
			name:          "upgrade-stamped DERIVED with flag on still credits assigned-missed-invalid and does not log",
			stampDerived:  true,
			applySampled:  true,
			wantValidated: wantDerived,
		},
		{
			name:           "Put omitted pass_count is SAMPLED; flag off keeps derived punishment and logs sampled",
			putOmitted:     true,
			wantValidated:  wantDerived,
			wantSampledLog: true,
		},
		{
			name:           "Put omitted pass_count is SAMPLED; flag on applies sampled for punishment",
			putOmitted:     true,
			applySampled:   true,
			wantValidated:  wantSampled,
			wantSampledLog: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			k, _, ctx, mocks := setupDevshardEscrowTest(t)
			var infos, warns []string
			k.SetLoggerForTesting(captureSDKLogger{infos: &infos, warns: &warns})
			ms := keeper.NewMsgServerImpl(k)

			keyH1, err := dcrdsecp.GeneratePrivateKey()
			require.NoError(t, err)
			keyH2, err := dcrdsecp.GeneratePrivateKey()
			require.NoError(t, err)
			addrH1 := cosmosAddressFromDcrdKey(keyH1).String()
			addrH2 := cosmosAddressFromDcrdKey(keyH2).String()
			setParticipantForDevshardTest(t, k, ctx, addrH1)
			setParticipantForDevshardTest(t, k, ctx, addrH2)
			require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
			setActiveParticipantsForDevshardTest(t, k, ctx, 5, addrH1, addrH2)
			if tc.applySampled {
				enableApplySampledPassCount(t, k, ctx)
			}

			version := validApprovedVersion(settlementVersion)
			switch {
			case tc.stampDerived:
				require.NoError(t, k.SetApprovedVersion(ctx, version))
				version.PassCount = types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED
				require.NoError(t, k.SetVersionPolicy(ctx, types.DevshardVersionPolicy{
					Name: version.Name, PassCount: version.PassCount,
				}))
				require.NoError(t, k.SetApprovedVersion(ctx, version))
			case tc.putOmitted:
				_, err = ms.PutDevshardApprovedVersion(ctx, &types.MsgPutDevshardApprovedVersion{
					Authority: k.GetAuthority(),
					Version:   version,
				})
				require.NoError(t, err)
				pol, found, err := k.GetVersionPolicy(ctx, settlementVersion)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, types.DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED, pol.PassCount)
			}

			creator := sdk.AccAddress(make([]byte, 20))
			creator[0] = 0x23
			escrow := types.DevshardEscrow{
				Id:             1,
				Creator:        creator.String(),
				Amount:         5_000,
				Slots:          []string{addrH1, addrH1, addrH2, addrH2},
				EpochIndex:     5,
				Settled:        false,
				ValidationRate: 1000,
			}
			_, err = k.StoreDevshardEscrow(ctx, &escrow, 1)
			require.NoError(t, err)

			hostStats := []*types.DevshardSettlementHostStats{
				{SlotId: 0, Missed: 0, Invalid: 0, Cost: 10, Validated: 10, Finished: 5},
				{SlotId: 1, Missed: 0, Invalid: 0, Cost: 20, Validated: 10, Finished: 5},
				{SlotId: 2, Missed: 0, Invalid: 0, Cost: 30, Validated: 10, Finished: 5},
				{SlotId: 3, Missed: 0, Invalid: 0, Cost: 40, Validated: 10, Finished: 5},
			}
			msg := buildSettlementTestDataWithNonce(t, escrow, []*dcrdsecp.PrivateKey{keyH1, keyH1, keyH2, keyH2}, hostStats, 8, 20)

			mocks.BankKeeper.EXPECT().
				SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
				Return(nil)
			mocks.BankKeeper.EXPECT().
				LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				AnyTimes()

			_, err = ms.SettleDevshardEscrow(ctx, msg)
			require.NoError(t, err)

			h1, found := k.GetParticipant(ctx, addrH1)
			require.True(t, found)
			require.Equal(t, tc.wantValidated, h1.CurrentEpochStats.ValidatedInferences)
			h2, found := k.GetParticipant(ctx, addrH2)
			require.True(t, found)
			require.Equal(t, tc.wantValidated, h2.CurrentEpochStats.ValidatedInferences)

			sampledLogged := slices.Contains(warns, "devshard derived pass count exceeds SPRT cap") ||
				slices.Contains(infos, "devshard sampled pass count")
			require.Equal(t, tc.wantSampledLog, sampledLogged)
		})
	}
}

func TestSettleDevshardEscrow_AggregatesParticipantStatsWithRemainderSlots(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keyH1, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)
	keyH2, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)

	addrH1 := cosmosAddressFromDcrdKey(keyH1).String()
	addrH2 := cosmosAddressFromDcrdKey(keyH2).String()
	setParticipantForDevshardTest(t, k, ctx, addrH1)
	setParticipantForDevshardTest(t, k, ctx, addrH2)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, addrH1, addrH2)
	require.NoError(t, k.SetVersionPolicy(ctx, types.DevshardVersionPolicy{
		Name:      "dev",
		PassCount: types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED,
	}))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x22
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     5_000,
		Slots:      []string{addrH1, addrH2, addrH1, addrH2},
		EpochIndex: 5,
		Settled:    false,
	}
	_, err = k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	hostStats := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Missed: 1, Invalid: 0, Cost: 10},
		{SlotId: 1, Missed: 0, Invalid: 1, Cost: 20},
		{SlotId: 2, Missed: 0, Invalid: 0, Cost: 30},
		{SlotId: 3, Missed: 1, Invalid: 0, Cost: 40},
	}
	msg := buildSettlementTestDataWithNonce(t, escrow, []*dcrdsecp.PrivateKey{keyH1, keyH2, keyH1, keyH2}, hostStats, 8, 6)

	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		Return(nil)
	mocks.BankKeeper.EXPECT().
		LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes()

	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)

	// nonce 6 with 4 slots gives slot upper bounds: slot 0 -> 1, slot 1 -> 2, slot 2 -> 2, slot 3 -> 1.
	participantH1, found := k.GetParticipant(ctx, addrH1)
	require.True(t, found)
	require.Equal(t, uint64(2), participantH1.CurrentEpochStats.InferenceCount)
	require.Equal(t, uint64(1), participantH1.CurrentEpochStats.MissedRequests)
	require.Equal(t, uint64(0), participantH1.CurrentEpochStats.InvalidatedInferences)
	require.Equal(t, uint64(2), participantH1.CurrentEpochStats.ValidatedInferences)

	participantH2, found := k.GetParticipant(ctx, addrH2)
	require.True(t, found)
	require.Equal(t, uint64(2), participantH2.CurrentEpochStats.InferenceCount)
	require.Equal(t, uint64(1), participantH2.CurrentEpochStats.MissedRequests)
	require.Equal(t, uint64(1), participantH2.CurrentEpochStats.InvalidatedInferences)
	require.Equal(t, uint64(1), participantH2.CurrentEpochStats.ValidatedInferences)
}

func TestSettleDevshardEscrow_PreviousEpochSettlementAllowedWithoutParticipantStats(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	for _, addr := range slots {
		setParticipantForDevshardTest(t, k, ctx, addr)
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 6))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x31
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     7_000_000_000,
		Slots:      slots,
		EpochIndex: 5,
		Settled:    false,
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	costPerSlot := uint64(100_000_000)
	fees := uint64(200_000_000)
	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(int(types.DefaultDevshardGroupSize), costPerSlot), fees)

	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, gomock.Any(), gomock.Any(), gomock.Eq("devshard_escrow_payment")).
		Return(nil).
		Times(int(types.DefaultDevshardGroupSize))
	expectedRefund := escrow.Amount - uint64(types.DefaultDevshardGroupSize)*costPerSlot - fees
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		DoAndReturn(func(_ context.Context, _ string, _ sdk.AccAddress, coins sdk.Coins, _ string) error {
			require.Len(t, coins, 1)
			require.Equal(t, expectedRefund, coins[0].Amount.Uint64())
			return nil
		})

	resp, err := ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
	require.NotNil(t, resp)

	for _, addr := range slots {
		participant, found := k.GetParticipant(ctx, addr)
		require.True(t, found)
		require.Equal(t, int64(0), participant.CoinBalance)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.EarnedCoins)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.InferenceCount)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.MissedRequests)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.InvalidatedInferences)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.ValidatedInferences)
	}
}

func TestSettleDevshardEscrow_PreviousEpochSettlementUsesClaimRecipient(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	key, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)
	participant := cosmosAddressFromDcrdKey(key)
	recipient := sdk.AccAddress(make([]byte, 20))
	recipient[0] = 0x44

	keys := make([]*dcrdsecp.PrivateKey, int(types.DefaultDevshardGroupSize))
	slots := make([]string, int(types.DefaultDevshardGroupSize))
	for i := 0; i < int(types.DefaultDevshardGroupSize); i++ {
		keys[i] = key
		slots[i] = participant.String()
	}
	setParticipantForDevshardTest(t, k, ctx, participant.String())
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 6))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x33
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     7_000_000_000,
		Slots:      slots,
		EpochIndex: 5,
		Settled:    false,
	}
	_, err = k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, participant, escrow.EpochIndex, recipient.String()))

	costPerSlot := uint64(100_000_000)
	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(int(types.DefaultDevshardGroupSize), costPerSlot), 0)

	expectedPayout, err := types.GetCoins(int64(uint64(types.DefaultDevshardGroupSize) * costPerSlot))
	require.NoError(t, err)
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, recipient, expectedPayout, gomock.Eq("devshard_escrow_payment")).
		Return(nil)
	expectedRefund := escrow.Amount - uint64(types.DefaultDevshardGroupSize)*costPerSlot
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		DoAndReturn(func(_ context.Context, _ string, _ sdk.AccAddress, coins sdk.Coins, _ string) error {
			require.Len(t, coins, 1)
			require.Equal(t, expectedRefund, coins[0].Amount.Uint64())
			return nil
		})

	resp, err := ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
	require.NotNil(t, resp)
}

func TestSettleDevshardEscrow_PreviousEpochBlockedClaimRecipientPaysParticipant(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	key, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)
	participant := cosmosAddressFromDcrdKey(key)
	blocked := authtypes.NewModuleAddress(authtypes.FeeCollectorName)

	keys := make([]*dcrdsecp.PrivateKey, int(types.DefaultDevshardGroupSize))
	slots := make([]string, int(types.DefaultDevshardGroupSize))
	for i := 0; i < int(types.DefaultDevshardGroupSize); i++ {
		keys[i] = key
		slots[i] = participant.String()
	}
	setParticipantForDevshardTest(t, k, ctx, participant.String())
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 6))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x33
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     7_000_000_000,
		Slots:      slots,
		EpochIndex: 5,
		Settled:    false,
	}
	_, err = k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, participant, escrow.EpochIndex, blocked.String()))

	costPerSlot := uint64(100_000_000)
	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(int(types.DefaultDevshardGroupSize), costPerSlot), 0)

	expectedPayout, err := types.GetCoins(int64(uint64(types.DefaultDevshardGroupSize) * costPerSlot))
	require.NoError(t, err)
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, participant, expectedPayout, gomock.Eq("devshard_escrow_payment")).
		Return(nil)
	expectedRefund := escrow.Amount - uint64(types.DefaultDevshardGroupSize)*costPerSlot
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		DoAndReturn(func(_ context.Context, _ string, _ sdk.AccAddress, coins sdk.Coins, _ string) error {
			require.Len(t, coins, 1)
			require.Equal(t, expectedRefund, coins[0].Amount.Uint64())
			return nil
		})

	resp, err := ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
	require.NotNil(t, resp)

	stored, found := k.GetDevshardEscrow(ctx, escrow.Id)
	require.True(t, found)
	require.True(t, stored.Settled)
}

func TestSettleDevshardEscrow_AfterAccountSettleDoesNotRollIntoNextEpochStats(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	for _, addr := range slots {
		setParticipantForDevshardTest(t, k, ctx, addr)
		require.NoError(t, k.SetEpochPerformanceSummary(ctx, types.EpochPerformanceSummary{
			EpochIndex:    5,
			ParticipantId: addr,
		}))
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, slots...)

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x51
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     7_000_000_000,
		Slots:      slots,
		EpochIndex: 5,
		Settled:    false,
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	costPerSlot := uint64(100_000_000)
	fees := uint64(200_000_000)
	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(int(types.DefaultDevshardGroupSize), costPerSlot), fees)

	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, gomock.Any(), gomock.Any(), gomock.Eq("devshard_escrow_payment")).
		Return(nil).
		Times(int(types.DefaultDevshardGroupSize))
	expectedRefund := escrow.Amount - uint64(types.DefaultDevshardGroupSize)*costPerSlot - fees
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		DoAndReturn(func(_ context.Context, _ string, _ sdk.AccAddress, coins sdk.Coins, _ string) error {
			require.Len(t, coins, 1)
			require.Equal(t, expectedRefund, coins[0].Amount.Uint64())
			return nil
		})

	resp, err := ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
	require.NotNil(t, resp)

	for _, addr := range slots {
		participant, found := k.GetParticipant(ctx, addr)
		require.True(t, found)
		require.Equal(t, int64(0), participant.CoinBalance)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.EarnedCoins)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.InferenceCount)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.MissedRequests)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.InvalidatedInferences)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.ValidatedInferences)
	}
}

func TestSettleDevshardEscrow_PreviousEpochSettlementDoesNotRollIntoCurrentEpochActiveParticipants(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	for _, addr := range slots {
		setParticipantForDevshardTest(t, k, ctx, addr)
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 6))
	setActiveParticipantsForDevshardTest(t, k, ctx, 6, slots...)

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x32
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     7_000_000_000,
		Slots:      slots,
		EpochIndex: 5,
		Settled:    false,
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	costPerSlot := uint64(100_000_000)
	fees := uint64(200_000_000)
	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(int(types.DefaultDevshardGroupSize), costPerSlot), fees)

	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, gomock.Any(), gomock.Any(), gomock.Eq("devshard_escrow_payment")).
		Return(nil).
		Times(int(types.DefaultDevshardGroupSize))
	expectedRefund := escrow.Amount - uint64(types.DefaultDevshardGroupSize)*costPerSlot - fees
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		DoAndReturn(func(_ context.Context, _ string, _ sdk.AccAddress, coins sdk.Coins, _ string) error {
			require.Len(t, coins, 1)
			require.Equal(t, expectedRefund, coins[0].Amount.Uint64())
			return nil
		})

	resp, err := ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
	require.NotNil(t, resp)

	for _, addr := range slots {
		participant, found := k.GetParticipant(ctx, addr)
		require.True(t, found)
		require.Equal(t, int64(0), participant.CoinBalance)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.EarnedCoins)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.InferenceCount)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.MissedRequests)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.InvalidatedInferences)
		require.Equal(t, uint64(0), participant.CurrentEpochStats.ValidatedInferences)
	}
	it, err := k.AdditionalWork.Iterate(ctx, nil)
	require.NoError(t, err)
	defer it.Close()
	require.False(t, it.Valid(), "late settlements must not earn additional work coins")
}

func TestSettleDevshardEscrow_CurrentEpochParticipantOutsideActiveSetPaidImmediatelyWithoutParticipantStateChange(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	for _, addr := range slots {
		setParticipantForDevshardTest(t, k, ctx, addr)
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, slots[:int(types.DefaultDevshardGroupSize)-1]...)

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x41
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     7_000_000_000,
		Slots:      slots,
		EpochIndex: 5,
		Settled:    false,
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	costPerSlot := uint64(100_000_000)
	fees := uint64(200_000_000)
	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(int(types.DefaultDevshardGroupSize), costPerSlot), fees)

	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, gomock.Any(), gomock.Any(), gomock.Eq("devshard_escrow_payment")).
		Return(nil).
		Times(1)
	expectedRefund := escrow.Amount - uint64(types.DefaultDevshardGroupSize)*costPerSlot - fees
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		DoAndReturn(func(_ context.Context, _ string, _ sdk.AccAddress, coins sdk.Coins, _ string) error {
			require.Len(t, coins, 1)
			require.Equal(t, expectedRefund, coins[0].Amount.Uint64())
			return nil
		})
	mocks.BankKeeper.EXPECT().
		LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes()

	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)

	activeParticipant, found := k.GetParticipant(ctx, slots[0])
	require.True(t, found)
	require.Equal(t, int64(costPerSlot)+int64(fees/uint64(types.DefaultDevshardGroupSize)), activeParticipant.CoinBalance)
	require.Equal(t, costPerSlot+fees/uint64(types.DefaultDevshardGroupSize), activeParticipant.CurrentEpochStats.EarnedCoins)

	inactiveParticipant, found := k.GetParticipant(ctx, slots[int(types.DefaultDevshardGroupSize)-1])
	require.True(t, found)
	require.Equal(t, int64(0), inactiveParticipant.CoinBalance)
	require.Equal(t, uint64(0), inactiveParticipant.CurrentEpochStats.EarnedCoins)
	require.Equal(t, uint64(0), inactiveParticipant.CurrentEpochStats.InferenceCount)
	require.Equal(t, uint64(0), inactiveParticipant.CurrentEpochStats.MissedRequests)
	require.Equal(t, uint64(0), inactiveParticipant.CurrentEpochStats.InvalidatedInferences)
	require.Equal(t, uint64(0), inactiveParticipant.CurrentEpochStats.ValidatedInferences)
}

func TestSettleDevshardEscrow_OlderThanPreviousEpochRejected(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	for _, addr := range slots {
		setParticipantForDevshardTest(t, k, ctx, addr)
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 7))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x31
	escrow := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     7_000_000_000,
		Slots:      slots,
		EpochIndex: 5,
		Settled:    false,
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(int(types.DefaultDevshardGroupSize), 0), 0)

	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "current or previous epoch")
}

func TestSettleDevshardEscrow_AllowlistBlocks(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xCC
	escrow := types.DevshardEscrow{
		Id:      1,
		Creator: creator.String(),
		Amount:  7_000_000_000,
		Slots:   make([]string, int(types.DefaultDevshardGroupSize)),
		Settled: false,
	}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)

	// Set params with allowlist NOT containing the escrow creator.
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.DevshardEscrowParams = &types.DevshardEscrowParams{
		MinAmount:               types.DefaultDevshardEscrowMinAmount,
		MaxAmount:               types.DefaultDevshardEscrowMaxAmount,
		MaxEscrowsPerEpoch:      types.DefaultDevshardMaxEscrowsPerEpoch,
		GroupSize:               types.DefaultDevshardGroupSize,
		AllowedCreatorAddresses: []string{"gonka1someotheraddressxxxxxxxxxxxxxxxxxx"},
		TokenPrice:              types.DefaultDevshardTokenPrice,
		MaxNonce:                types.DefaultDevshardMaxNonce,
	}
	require.NoError(t, k.SetParams(ctx, params))

	_, err = ms.SettleDevshardEscrow(ctx, &types.MsgSettleDevshardEscrow{
		Settler:  creator.String(),
		EscrowId: 1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "address is not allowed to create devshard escrows")
}

func TestSettleDevshardEscrow_AssignedExcludesServiceNonces(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")
	keys, addrs := generateDevshardKeys(t, 2)
	for _, addr := range addrs {
		setParticipantForDevshardTest(t, k, ctx, addr)
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, addrs...)
	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x25
	escrow := types.DevshardEscrow{Id: 1, Creator: creator.String(), Amount: 5000,
		Slots: []string{addrs[0], addrs[0], addrs[1], addrs[1]}, EpochIndex: 5,
		CreateDevshardFee: 10, FeePerNonce: 7}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)
	stats := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Assigned: 0},
		{SlotId: 1, Assigned: 3, Missed: 1, Invalid: 1},
		{SlotId: 2, Assigned: 1},
		{SlotId: 3, Assigned: 0},
	}
	msg := buildSettlementTestDataWithVersion(t, escrow,
		[]*dcrdsecp.PrivateKey{keys[0], keys[0], keys[1], keys[1]}, stats, 10+4*7, 100, "v7")
	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		Return(nil)
	mocks.BankKeeper.EXPECT().
		LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes()
	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)

	first, found := k.GetParticipant(ctx, addrs[0])
	require.True(t, found)
	require.Equal(t, uint64(2), first.CurrentEpochStats.InferenceCount, "3 starts - 1 miss, even with 100 nonces")
	require.Equal(t, uint64(1), first.CurrentEpochStats.MissedRequests)
	require.Equal(t, uint64(1), first.CurrentEpochStats.InvalidatedInferences)
	require.Equal(t, uint64(1), first.CurrentEpochStats.ValidatedInferences)
	second, found := k.GetParticipant(ctx, addrs[1])
	require.True(t, found)
	require.Equal(t, uint64(1), second.CurrentEpochStats.InferenceCount, "empty slots contribute no inferred work")
	stored, found := k.GetDevshardEscrow(ctx, escrow.Id)
	require.True(t, found)
	require.True(t, stored.Settled)
}
