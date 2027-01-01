package app

import (
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authztypes "github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"
	protov2 "google.golang.org/protobuf/proto"

	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"

	"github.com/productscience/inference/testutil"
	keepertest "github.com/productscience/inference/testutil/keeper"

	blstypes "github.com/productscience/inference/x/bls/types"
)

// newTestContext creates a minimal sdk.Context suitable for unit tests.
func newTestContext() sdk.Context {
	return sdk.NewContext(nil, cmtproto.Header{}, false, log.NewNopLogger())
}

// --- Test FeeTx implementation ---

type testFeeTx struct {
	msgs []sdk.Msg
	fee  sdk.Coins
	gas  uint64
}

func (t testFeeTx) GetMsgs() []sdk.Msg                    { return t.msgs }
func (t testFeeTx) GetMsgsV2() ([]protov2.Message, error) { return nil, nil }
func (t testFeeTx) GetFee() sdk.Coins                     { return t.fee }
func (t testFeeTx) GetGas() uint64                        { return t.gas }
func (t testFeeTx) FeePayer() []byte                      { return nil }
func (t testFeeTx) FeeGranter() []byte                    { return nil }

// --- NetworkDutyFeeBypassDecorator tests ---

func TestNetworkDutyBypass_AllExemptMessages(t *testing.T) {
	// All creator-signed duty types get the bypass when signed by a registered
	// participant.
	exemptMsgs := func(c string) map[string]sdk.Msg {
		return map[string]sdk.Msg{
			"MsgSubmitPocBatch":                    &inferencetypes.MsgSubmitPocBatch{Creator: c},
			"MsgSubmitSeed":                        &inferencetypes.MsgSubmitSeed{Creator: c},
			"MsgMLNodeWeightDistribution":          &inferencetypes.MsgMLNodeWeightDistribution{Creator: c},
			"MsgSubmitPocValidationsV2":            &inferencetypes.MsgSubmitPocValidationsV2{Creator: c},
			"MsgClaimRewards":                      &inferencetypes.MsgClaimRewards{Creator: c},
			"MsgSubmitPoCChallengeValidations":     &inferencetypes.MsgSubmitPoCChallengeValidations{Creator: c},
			"MsgSubmitDealerPart":                  &blstypes.MsgSubmitDealerPart{Creator: c},
			"MsgSubmitVerificationVector":          &blstypes.MsgSubmitVerificationVector{Creator: c},
			"MsgSubmitGroupKeyValidationSignature": &blstypes.MsgSubmitGroupKeyValidationSignature{Creator: c},
			"MsgSubmitPartialSignature":            &blstypes.MsgSubmitPartialSignature{Creator: c},
			"MsgRespondDealerComplaints":           &blstypes.MsgRespondDealerComplaints{Creator: c},
		}
	}
	for name, msg := range exemptMsgs(testutil.Creator) {
		t.Run(name, func(t *testing.T) {
			k, ctx := keepertest.InferenceKeeper(t)
			ctx = ctx.WithMinGasPrices(sdk.DecCoins{sdk.NewDecCoin("ngonka", math.NewInt(10))})
			require.NoError(t, k.Participants.Set(ctx, sdk.MustAccAddressFromBech32(testutil.Creator),
				inferencetypes.Participant{Index: testutil.Creator, Address: testutil.Creator, Weight: -1}))
			require.NoError(t, k.SetEffectiveEpochIndex(ctx, dutyTestEpoch))
			require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(dutyTestEpoch, sdk.MustAccAddressFromBech32(testutil.Creator))))
			dec := NetworkDutyFeeBypassDecorator{InferenceKeeper: &k, Codec: testMsgCodec(t), GasCap: 10_000_000, Priority: 500_000}
			called, seen, err := runBypass(dec, ctx, msg)
			require.NoError(t, err)
			require.True(t, called)
			require.True(t, IsNetworkDutyBypassed(seen), "%s from a participant must be bypassed", name)
			require.Empty(t, seen.MinGasPrices())
		})
	}
}

func TestNetworkDutyBypass_NonExemptMessages(t *testing.T) {
	decorator := NetworkDutyFeeBypassDecorator{
		InferenceKeeper: nil,
		GasCap:          10_000_000,
		Priority:        500_000,
	}

	nonExemptMsgs := []sdk.Msg{
		&banktypes.MsgSend{},
		&stakingtypes.MsgDelegate{},
		// MsgPoCV2StoreCommit is intentionally non-exempt: it carries the
		// count-proportional sybil-defense fee defined in FeeParams. See
		// chargePoCV2StoreCommitGas in msg_server_poc_v2_commit.go.
		&inferencetypes.MsgPoCV2StoreCommit{},
		&inferencetypes.MsgSubmitHardwareDiff{},
		&inferencetypes.MsgSubmitNewParticipant{},
	}

	for _, msg := range nonExemptMsgs {
		tx := testFeeTx{msgs: []sdk.Msg{msg}, gas: 100_000}
		ctx := newTestContext().WithMinGasPrices(sdk.DecCoins{sdk.NewDecCoin("ngonka", math.NewInt(10))})

		nextCalled := false
		_, err := decorator.AnteHandle(ctx, tx, false, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
			nextCalled = true
			// Verify bypass flag was NOT set
			require.False(t, IsNetworkDutyBypassed(ctx), "bypass flag should NOT be set for %T", msg)
			// Verify min gas prices were NOT cleared
			require.NotEmpty(t, ctx.MinGasPrices(), "min gas prices should NOT be cleared for %T", msg)
			return ctx, nil
		})
		require.NoError(t, err, "non-exempt message %T should still pass through", msg)
		require.True(t, nextCalled, "next handler should be called for %T", msg)
	}
}

func TestNetworkDutyBypass_MixedMessages_NoBypass(t *testing.T) {
	decorator := NetworkDutyFeeBypassDecorator{
		InferenceKeeper: nil,
		GasCap:          10_000_000,
		Priority:        500_000,
	}

	// Mix of exempt and non-exempt: bypass should NOT apply
	tx := testFeeTx{
		msgs: []sdk.Msg{
			&inferencetypes.MsgClaimRewards{},
			&banktypes.MsgSend{}, // non-exempt
		},
		gas: 100_000,
	}
	ctx := newTestContext().WithMinGasPrices(sdk.DecCoins{sdk.NewDecCoin("ngonka", math.NewInt(10))})

	_, err := decorator.AnteHandle(ctx, tx, false, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		require.False(t, IsNetworkDutyBypassed(ctx), "mixed tx should NOT be bypassed")
		return ctx, nil
	})
	require.NoError(t, err)
}

func TestNetworkDutyBypass_GasCapEnforced(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.Participants.Set(ctx, sdk.MustAccAddressFromBech32(testutil.Creator),
		inferencetypes.Participant{Index: testutil.Creator, Address: testutil.Creator, Weight: -1}))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, dutyTestEpoch))
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(dutyTestEpoch, sdk.MustAccAddressFromBech32(testutil.Creator))))
	dec := NetworkDutyFeeBypassDecorator{InferenceKeeper: &k, Codec: testMsgCodec(t), GasCap: 10_000_000, Priority: 500_000}

	// Gas exceeds cap: should reject (participant passes the gate, then hits the cap).
	tx := testFeeTx{msgs: []sdk.Msg{&inferencetypes.MsgClaimRewards{Creator: testutil.Creator}}, gas: 20_000_000}
	_, err := dec.AnteHandle(ctx, tx, false, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		t.Fatal("next should not be called when gas exceeds cap")
		return ctx, nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds cap")
}

// --- inferencetypes.IsNetworkDuty tests ---

func TestIsExemptMessageType(t *testing.T) {
	// Exempt
	require.True(t, inferencetypes.IsNetworkDuty(&inferencetypes.MsgSubmitPocBatch{}))
	require.True(t, inferencetypes.IsNetworkDuty(&inferencetypes.MsgSubmitSeed{}))
	require.True(t, inferencetypes.IsNetworkDuty(&inferencetypes.MsgSubmitPocValidationsV2{}))
	require.True(t, inferencetypes.IsNetworkDuty(&inferencetypes.MsgMLNodeWeightDistribution{}))
	require.True(t, inferencetypes.IsNetworkDuty(&blstypes.MsgSubmitDealerPart{}))
	require.True(t, inferencetypes.IsNetworkDuty(&blstypes.MsgSubmitVerificationVector{}))
	require.True(t, inferencetypes.IsNetworkDuty(&blstypes.MsgSubmitGroupKeyValidationSignature{}))
	require.True(t, inferencetypes.IsNetworkDuty(&blstypes.MsgSubmitPartialSignature{}))
	require.True(t, inferencetypes.IsNetworkDuty(&blstypes.MsgRespondDealerComplaints{}))
	require.True(t, inferencetypes.IsNetworkDuty(&inferencetypes.MsgClaimRewards{}))

	// Not exempt
	require.False(t, inferencetypes.IsNetworkDuty(&inferencetypes.MsgSubmitHardwareDiff{}))
	require.False(t, inferencetypes.IsNetworkDuty(&inferencetypes.MsgPoCV2StoreCommit{}))     // intentional sybil-defense fee via chargePoCV2StoreCommitGas
	require.False(t, inferencetypes.IsNetworkDuty(&inferencetypes.MsgCreateDevshardEscrow{})) // user-driven, paid
	require.False(t, inferencetypes.IsNetworkDuty(&inferencetypes.MsgSettleDevshardEscrow{})) // signed by the escrow creator, priced by the devshard group
	require.False(t, inferencetypes.IsNetworkDuty(&inferencetypes.MsgSubmitNewParticipant{}))
	require.False(t, inferencetypes.IsNetworkDuty(&banktypes.MsgSend{}))
	require.False(t, inferencetypes.IsNetworkDuty(&stakingtypes.MsgDelegate{}))
}

// --- MsgExec recursive unwrapping tests ---

func TestNetworkDutyBypass_MsgExec_FailsClosedWithNilKeeper(t *testing.T) {
	// With nil keeper, MsgExec should fail closed (not bypassed)
	// even if the inner message is exempt.
	decorator := NetworkDutyFeeBypassDecorator{
		InferenceKeeper: nil,
		GasCap:          10_000_000,
		Priority:        500_000,
	}

	execMsg := &authztypes.MsgExec{
		Grantee: "cosmos1test",
		// Inner messages would need UnpackAny which requires a codec,
		// so with nil keeper we fail closed before even checking inners.
	}

	tx := testFeeTx{msgs: []sdk.Msg{execMsg}, gas: 100_000}
	ctx := newTestContext().WithMinGasPrices(sdk.DecCoins{sdk.NewDecCoin("ngonka", math.NewInt(10))})

	_, err := decorator.AnteHandle(ctx, tx, false, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		// MsgExec with nil keeper should NOT be bypassed
		require.False(t, IsNetworkDutyBypassed(ctx), "MsgExec should fail closed with nil keeper")
		require.NotEmpty(t, ctx.MinGasPrices(), "min gas prices should NOT be cleared for MsgExec with nil keeper")
		return ctx, nil
	})
	require.NoError(t, err)
}

func TestIsNetworkDuty_MsgExec_FailsClosed(t *testing.T) {
	// Direct test of isNetworkDuty with MsgExec
	execMsg := &authztypes.MsgExec{Grantee: "cosmos1test"}

	// nil keeper: fail closed
	require.False(t, isNetworkDuty(execMsg, nil),
		"MsgExec should fail closed with nil keeper")
}

func TestIsNetworkDuty_EmptyMsgExec_NotDuty(t *testing.T) {
	k, _ := keepertest.InferenceKeeper(t)
	ir := k.Codec().(codec.ProtoCodecMarshaler).InterfaceRegistry()
	authztypes.RegisterInterfaces(ir)

	empty := &authztypes.MsgExec{Grantee: "cosmos1test"}
	require.False(t, isNetworkDuty(empty, &k),
		"empty MsgExec must not be treated as an all-exempt network duty")

	decorator := NetworkDutyFeeBypassDecorator{
		InferenceKeeper: &k,
		GasCap:          10_000_000,
		Priority:        10_000_000,
	}
	tx := testFeeTx{msgs: []sdk.Msg{empty}, gas: 100_000}
	ctx := newTestContext().WithMinGasPrices(sdk.DecCoins{sdk.NewDecCoin("ngonka", math.NewInt(10))})
	_, err := decorator.AnteHandle(ctx, tx, false, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		require.False(t, IsNetworkDutyBypassed(ctx), "empty MsgExec must not get the duty bypass")
		require.NotEmpty(t, ctx.MinGasPrices())
		return ctx, nil
	})
	require.NoError(t, err)
}

func TestUnwrapFeeMsgs_EmptyMsgExecRejected(t *testing.T) {
	k, _ := keepertest.InferenceKeeper(t)
	ir := k.Codec().(codec.ProtoCodecMarshaler).InterfaceRegistry()
	authztypes.RegisterInterfaces(ir)
	inferencetypes.RegisterInterfaces(ir)

	_, err := unwrapFeeMsgs([]sdk.Msg{&authztypes.MsgExec{Grantee: "cosmos1test"}}, &k)
	require.Error(t, err)
	require.Contains(t, err.Error(), "empty MsgExec")

	grantee := sdk.AccAddress("granteeaddr________")
	innerEmpty := authztypes.NewMsgExec(grantee, []sdk.Msg{})
	outer := authztypes.NewMsgExec(grantee, []sdk.Msg{&innerEmpty})
	_, err = unwrapFeeMsgs([]sdk.Msg{&outer}, &k)
	require.Error(t, err, "nested empty MsgExec must be rejected at every depth")
}

func TestIsNetworkDuty_MsgExec_OneLevelDuty(t *testing.T) {
	k, _ := keepertest.InferenceKeeper(t)
	ir := k.Codec().(codec.ProtoCodecMarshaler).InterfaceRegistry()
	authztypes.RegisterInterfaces(ir)
	inferencetypes.RegisterInterfaces(ir)

	grantee := sdk.AccAddress("granteeaddr________")
	exec := authztypes.NewMsgExec(grantee, []sdk.Msg{&inferencetypes.MsgClaimRewards{}})
	require.True(t, isNetworkDuty(&exec, &k), "one-level DAPI MsgExec of a duty must still classify as duty")

	mixed := authztypes.NewMsgExec(grantee, []sdk.Msg{
		&inferencetypes.MsgClaimRewards{},
		&inferencetypes.MsgPoCV2StoreCommit{},
	})
	require.False(t, isNetworkDuty(&mixed, &k), "mixed duty+paying MsgExec must not bypass")
}

func TestIsNetworkDuty_NonExecNonExempt(t *testing.T) {
	// Non-MsgExec, non-exempt message
	require.False(t, isNetworkDuty(&banktypes.MsgSend{}, nil))
	require.False(t, isNetworkDuty(&inferencetypes.MsgPoCV2StoreCommit{}, nil))
}

func TestIsNetworkDuty_ExemptDirectMessage(t *testing.T) {
	// Direct exempt message (not wrapped in MsgExec)
	require.True(t, isNetworkDuty(&blstypes.MsgSubmitDealerPart{}, nil))
}

// --- GonkaFeeChecker tests ---

func TestGonkaFeeChecker_SufficientFee(t *testing.T) {
	// nil keeper = 0 min gas price = any fee accepted
	checker := GonkaFeeChecker(nil, nil)

	tx := testFeeTx{
		msgs: []sdk.Msg{&banktypes.MsgSend{}},
		fee:  sdk.NewCoins(sdk.NewCoin("ngonka", math.NewInt(0))),
		gas:  100_000,
	}
	ctx := newTestContext()

	feeCoins, priority, err := checker(ctx, tx)
	require.NoError(t, err)
	require.NotNil(t, feeCoins)
	require.Equal(t, int64(0), priority)
}

func TestGonkaFeeChecker_BypassFlag(t *testing.T) {
	checker := GonkaFeeChecker(nil, nil)

	// Zero fee tx with bypass flag: should pass
	tx := testFeeTx{
		msgs: []sdk.Msg{&banktypes.MsgSend{}},
		fee:  sdk.Coins{},
		gas:  100_000,
	}
	ctx := newTestContext().WithValue(networkDutyFeeBypassKey{}, true)

	feeCoins, _, err := checker(ctx, tx)
	require.NoError(t, err)
	require.Empty(t, feeCoins)
}

func TestGonkaFeeChecker_BypassPreservesPriority(t *testing.T) {
	checker := GonkaFeeChecker(nil, nil)

	tx := testFeeTx{
		msgs: []sdk.Msg{&banktypes.MsgSend{}},
		fee:  sdk.Coins{},
		gas:  100_000,
	}
	// Simulate what the bypass decorator does: set flag and priority.
	ctx := newTestContext().
		WithValue(networkDutyFeeBypassKey{}, true).
		WithPriority(500_000)

	_, priority, err := checker(ctx, tx)
	require.NoError(t, err)
	require.Equal(t, int64(500_000), priority)
}

func TestGonkaFeeChecker_Priority(t *testing.T) {
	checker := GonkaFeeChecker(nil, nil)

	// Higher fee = higher priority
	tx := testFeeTx{
		msgs: []sdk.Msg{&banktypes.MsgSend{}},
		fee:  sdk.NewCoins(sdk.NewCoin("ngonka", math.NewInt(1_000_000))),
		gas:  100_000,
	}
	ctx := newTestContext()

	_, priority, err := checker(ctx, tx)
	require.NoError(t, err)
	require.Equal(t, int64(10), priority) // 1_000_000 / 100_000 = 10
}

// --- FeeParams tests ---

func TestDefaultFeeParams(t *testing.T) {
	fp := inferencetypes.DefaultFeeParams()
	require.Equal(t, uint64(0), fp.MinGasPriceNgonka)
	require.Equal(t, uint64(500_000), fp.BaseValidationGas)
	require.Equal(t, uint64(100), fp.GasPerPocCount)
	require.Equal(t, []string{inferencetypes.FeeGroupEpoch, inferencetypes.FeeGroupCosmos}, fp.EnabledFeeGroups)
	require.NoError(t, fp.Validate())
	require.NotNil(t, fp.GroupByName(inferencetypes.FeeGroupEpoch))
}

func TestFeeParamsMarshalRoundtrip(t *testing.T) {
	fp := &inferencetypes.FeeParams{
		MinGasPriceNgonka: 42,
		BaseValidationGas: 123_456,
		GasPerPocCount:    789,
	}

	bz, err := fp.Marshal()
	require.NoError(t, err)

	fp2 := &inferencetypes.FeeParams{}
	require.NoError(t, fp2.Unmarshal(bz))
	require.Equal(t, fp, fp2)
}

func TestGonkaFeeChecker_GroupPolarity(t *testing.T) {
	exempt := inferencetypes.IsNetworkDuty
	fp := inferencetypes.DefaultFeeParams()
	require.Equal(t, uint64(1), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgPoCV2StoreCommit{}}, exempt))
	require.Equal(t, uint64(1), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgSubmitHardwareDiff{}}, exempt))

	epoch := fp.GroupByName(inferencetypes.FeeGroupEpoch)
	require.NotNil(t, epoch)
	epoch.MinGasPrice = 10
	fp.EnabledFeeGroups = []string{inferencetypes.FeeGroupEpoch}

	require.Equal(t, uint64(10), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgPoCV2StoreCommit{}}, exempt))
	require.Equal(t, uint64(10), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgSubmitHardwareDiff{}}, exempt))
	require.Equal(t, uint64(10), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgSetClaimRecipients{}}, exempt))
	require.Equal(t, uint64(10), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgSubmitUnitOfComputePriceProposal{}}, exempt))
	require.Equal(t, uint64(0), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgUpdateParams{}}, exempt), "governance stays free while disabled")
	require.Equal(t, uint64(0), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgSubmitSeed{}}, exempt), "seed stays ante-exempt")
	require.Equal(t, uint64(0), fp.EnabledPayingPrice([]sdk.Msg{&banktypes.MsgSend{}}, exempt), "cosmos off")
	require.Equal(t, uint64(10), fp.EnabledPayingPrice([]sdk.Msg{
		&inferencetypes.MsgSubmitSeed{},
		&inferencetypes.MsgPoCV2StoreCommit{},
	}, exempt), "mixed fail-closed")

	fp.EnabledFeeGroups = []string{inferencetypes.FeeGroupCosmos}
	require.Equal(t, uint64(0), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgPoCV2StoreCommit{}}, exempt))
	fp.GroupByName(inferencetypes.FeeGroupCosmos).MinGasPrice = 7
	require.Equal(t, uint64(7), fp.EnabledPayingPrice([]sdk.Msg{&banktypes.MsgSend{}}, exempt))

	fp.EnabledFeeGroups = []string{inferencetypes.FeeGroupBLS}
	require.Equal(t, uint64(0), fp.EnabledPayingPrice([]sdk.Msg{&blstypes.MsgSubmitDealerPart{}}, exempt), "bls duties still exempt")

	fp.Groups = append(fp.Groups, &inferencetypes.FeeGroup{Name: inferencetypes.FeeGroupGovernance, MinGasPrice: 3})
	fp.EnabledFeeGroups = []string{inferencetypes.FeeGroupGovernance}
	require.Equal(t, uint64(3), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgUpdateParams{}}, exempt), "direct governance msg pays only when the group is enabled")
	require.Equal(t, uint64(0), fp.EnabledPayingPrice([]sdk.Msg{&inferencetypes.MsgSetClaimRecipients{}}, exempt), "epoch msg does not pay the governance price")
}

func TestGonkaFeeChecker_MsgExecWithoutCodecRejected(t *testing.T) {
	checker := GonkaFeeChecker(nil, nil)
	tx := testFeeTx{
		msgs: []sdk.Msg{&authztypes.MsgExec{Grantee: "cosmos1test"}},
		fee:  sdk.Coins{},
		gas:  100_000,
	}
	_, _, err := checker(newTestContext(), tx)
	require.Error(t, err, "unclassifiable MsgExec must not be treated as fee-less")
}

func TestGonkaFeeChecker_NestedMsgExecPaysInner(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ir := k.Codec().(codec.ProtoCodecMarshaler).InterfaceRegistry()
	authztypes.RegisterInterfaces(ir)
	inferencetypes.RegisterInterfaces(ir)

	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := inferencetypes.DefaultFeeParams()
	epoch := fp.GroupByName(inferencetypes.FeeGroupEpoch)
	require.NotNil(t, epoch)
	epoch.MinGasPrice = 10
	fp.EnabledFeeGroups = []string{inferencetypes.FeeGroupEpoch}
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	grantee := sdk.AccAddress("granteeaddr________")
	inner := authztypes.NewMsgExec(grantee, []sdk.Msg{&inferencetypes.MsgPoCV2StoreCommit{}})
	outer := authztypes.NewMsgExec(grantee, []sdk.Msg{&inner})

	checker := GonkaFeeChecker(&k, testMsgCodec(t))
	tx := testFeeTx{
		msgs: []sdk.Msg{&outer},
		fee:  sdk.Coins{},
		gas:  100_000,
	}
	_, _, err = checker(ctx, tx)
	require.Error(t, err, "nested MsgExec of StoreCommit must require epoch fees")

	tx.fee = sdk.NewCoins(sdk.NewCoin("ngonka", math.NewInt(1_000_000)))
	_, _, err = checker(ctx, tx)
	require.NoError(t, err)
}

func TestGonkaFeeChecker_EmptyMsgExecRejected(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ir := k.Codec().(codec.ProtoCodecMarshaler).InterfaceRegistry()
	authztypes.RegisterInterfaces(ir)

	checker := GonkaFeeChecker(&k, testMsgCodec(t))
	tx := testFeeTx{
		msgs: []sdk.Msg{&authztypes.MsgExec{Grantee: "cosmos1test"}},
		fee:  sdk.Coins{},
		gas:  100_000,
	}
	_, _, err := checker(ctx, tx)
	require.Error(t, err, "empty MsgExec must not be treated as fee-less")
}

func TestGonkaFeeChecker_OneLevelMsgExecPaysInner(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ir := k.Codec().(codec.ProtoCodecMarshaler).InterfaceRegistry()
	authztypes.RegisterInterfaces(ir)
	inferencetypes.RegisterInterfaces(ir)

	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := inferencetypes.DefaultFeeParams()
	epoch := fp.GroupByName(inferencetypes.FeeGroupEpoch)
	require.NotNil(t, epoch)
	epoch.MinGasPrice = 10
	fp.EnabledFeeGroups = []string{inferencetypes.FeeGroupEpoch}
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	grantee := sdk.AccAddress("granteeaddr________")
	exec := authztypes.NewMsgExec(grantee, []sdk.Msg{&inferencetypes.MsgPoCV2StoreCommit{}})
	checker := GonkaFeeChecker(&k, testMsgCodec(t))
	tx := testFeeTx{
		msgs: []sdk.Msg{&exec},
		fee:  sdk.Coins{},
		gas:  100_000,
	}
	_, _, err = checker(ctx, tx)
	require.Error(t, err, "one-level MsgExec of StoreCommit must require epoch fees")

	tx.fee = sdk.NewCoins(sdk.NewCoin("ngonka", math.NewInt(1_000_000)))
	_, _, err = checker(ctx, tx)
	require.NoError(t, err)

	// The duty inner must come from a registered participant, otherwise the
	// checker rejects the tx outright instead of pricing it.
	require.NoError(t, k.Participants.Set(ctx, sdk.MustAccAddressFromBech32(testutil.Creator),
		inferencetypes.Participant{Index: testutil.Creator, Address: testutil.Creator, Weight: -1}))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, dutyTestEpoch))
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(dutyTestEpoch, sdk.MustAccAddressFromBech32(testutil.Creator))))
	mixed := authztypes.NewMsgExec(grantee, []sdk.Msg{
		&inferencetypes.MsgClaimRewards{Creator: testutil.Creator},
		&inferencetypes.MsgPoCV2StoreCommit{},
	})
	tx.msgs = []sdk.Msg{&mixed}
	tx.fee = sdk.Coins{}
	_, _, err = checker(ctx, tx)
	require.Error(t, err, "mixed duty+paying MsgExec must use the paying inner's price")

	tx.fee = sdk.NewCoins(sdk.NewCoin("ngonka", math.NewInt(1_000_000)))
	_, _, err = checker(ctx, tx)
	require.NoError(t, err)
}

type extraGasRecorder struct {
	storetypes.GasMeter
	extra storetypes.Gas
}

func newExtraGasRecorder() *extraGasRecorder {
	return &extraGasRecorder{GasMeter: storetypes.NewInfiniteGasMeter()}
}

func (r *extraGasRecorder) ConsumeGas(amount storetypes.Gas, descriptor string) {
	if descriptor == "fee_group_period_base" || descriptor == "fee_group_extra" {
		r.extra += amount
	}
	r.GasMeter.ConsumeGas(amount, descriptor)
}

func TestFeeGroupRepeatedLenDecorator_ChargesWithoutHandler(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := inferencetypes.DefaultFeeParams()
	epoch := fp.GroupByName(inferencetypes.FeeGroupEpoch)
	require.NotNil(t, epoch)
	epoch.Msgs = append(epoch.Msgs, &inferencetypes.MsgGasRule{
		TypeUrl: sdk.MsgTypeURL(&inferencetypes.MsgSubmitPocValidationsV2{}),
		Func: &inferencetypes.MsgGasRule_RepeatedLen{
			RepeatedLen: &inferencetypes.RepeatedLenParams{GasPerUnit: 10, Field: "validations"},
		},
	})
	require.NoError(t, fp.Validate())
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	rec := newExtraGasRecorder()
	ctx = ctx.WithGasMeter(rec)
	decorator := FeeGroupRepeatedLenDecorator{InferenceKeeper: &k}
	tx := testFeeTx{
		msgs: []sdk.Msg{&inferencetypes.MsgSubmitPocValidationsV2{
			Validations: []*inferencetypes.PoCValidationEntryV2{{}, {}, {}},
		}},
	}
	nextCalled := false
	_, err = decorator.AnteHandle(ctx, tx, false, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		nextCalled = true
		return ctx, nil
	})
	require.NoError(t, err)
	require.True(t, nextCalled)
	require.Equal(t, storetypes.Gas(30), rec.extra, "repeated_len must charge from FeeParams without a handler call")
}

func TestFeeGroupRepeatedLenDecorator_SkipsStoreCommit(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := inferencetypes.DefaultFeeParams()
	epoch := fp.GroupByName(inferencetypes.FeeGroupEpoch)
	require.NotNil(t, epoch)
	for _, rule := range epoch.Msgs {
		if d := rule.GetStoredDelta(); d != nil {
			d.GasPerUnit = 100
			if rule.Base != nil {
				rule.Base.Gas = 500_000
			}
		}
	}
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	rec := newExtraGasRecorder()
	decorator := FeeGroupRepeatedLenDecorator{InferenceKeeper: &k}
	tx := testFeeTx{
		msgs: []sdk.Msg{&inferencetypes.MsgPoCV2StoreCommit{
			PocStageStartBlockHeight: 100,
			Entries:                  []*inferencetypes.PoCV2CommitEntry{{ModelId: "m", Count: 8}},
		}},
	}
	_, err = decorator.AnteHandle(ctx.WithGasMeter(rec), tx, false, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		return ctx, nil
	})
	require.NoError(t, err)
	require.Equal(t, storetypes.Gas(0), rec.extra, "stored_delta still belongs to the StoreCommit handler")
}

func TestMaxTxFeeDecorator(t *testing.T) {
	for _, simulate := range []bool{false, true} {
		for _, checkTx := range []bool{false, true} {
			for _, amount := range []int64{0, 1_000_000_000, MaxTxFeeNgonka, MaxTxFeeNgonka + 1, 10_000_000_000_000} {
				tx := testFeeTx{
					msgs: []sdk.Msg{&banktypes.MsgSend{Amount: sdk.NewCoins(sdk.NewInt64Coin("ngonka", 1_000_000_000_000))}},
					fee:  sdk.NewCoins(sdk.NewInt64Coin("ngonka", amount)), gas: 1_000_000_000,
				}
				called := false
				_, err := (MaxTxFeeDecorator{}).AnteHandle(newTestContext().WithIsCheckTx(checkTx), tx, simulate, func(ctx sdk.Context, tx sdk.Tx, sim bool) (sdk.Context, error) {
					called = true
					return ctx, nil
				})
				if amount > MaxTxFeeNgonka {
					require.ErrorContains(t, err, "transaction fee exceeds maximum")
					require.False(t, called, "must reject before fee deduction")
				} else {
					require.NoError(t, err)
					require.True(t, called)
				}
			}
		}
	}
}

// --- participant-gated bypass tests ---

func runBypass(dec NetworkDutyFeeBypassDecorator, ctx sdk.Context, msgs ...sdk.Msg) (bool, sdk.Context, error) {
	called := false
	var seen sdk.Context
	_, err := dec.AnteHandle(ctx, testFeeTx{msgs: msgs, gas: 100_000}, false,
		func(c sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) { called = true; seen = c; return c, nil })
	return called, seen, err
}

func TestNetworkDutyBypass_NonParticipant_NoBypass(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ctx = ctx.WithMinGasPrices(sdk.DecCoins{sdk.NewDecCoin("ngonka", math.NewInt(10))})
	// testutil.Executor is NOT registered as a participant.
	dec := NetworkDutyFeeBypassDecorator{InferenceKeeper: &k, Codec: testMsgCodec(t), GasCap: 10_000_000, Priority: 500_000}
	called, seen, err := runBypass(dec, ctx, &inferencetypes.MsgClaimRewards{Creator: testutil.Executor})
	require.NoError(t, err)
	require.True(t, called, "non-participant falls through to normal fee handling")
	require.False(t, IsNetworkDutyBypassed(seen), "non-participant must NOT be bypassed")
	require.NotEmpty(t, seen.MinGasPrices(), "min gas must NOT be cleared for a non-participant")
}

func TestNetworkDutyBypass_AuthzMsgExec_Participant_GetsBypass(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ctx = ctx.WithMinGasPrices(sdk.DecCoins{sdk.NewDecCoin("ngonka", math.NewInt(10))})
	require.NoError(t, k.Participants.Set(ctx, sdk.MustAccAddressFromBech32(testutil.Creator),
		inferencetypes.Participant{Index: testutil.Creator, Address: testutil.Creator, Weight: -1}))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, dutyTestEpoch))
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(dutyTestEpoch, sdk.MustAccAddressFromBech32(testutil.Creator))))
	dec := NetworkDutyFeeBypassDecorator{InferenceKeeper: &k, Codec: testMsgCodec(t), GasCap: 10_000_000, Priority: 500_000}

	inner, err := codectypes.NewAnyWithValue(&inferencetypes.MsgClaimRewards{Creator: testutil.Creator})
	require.NoError(t, err)
	exec := &authztypes.MsgExec{Grantee: testutil.Executor, Msgs: []*codectypes.Any{inner}}
	called, seen, err := runBypass(dec, ctx, exec)
	require.NoError(t, err)
	require.True(t, called)
	require.True(t, IsNetworkDutyBypassed(seen), "authz exec on behalf of a participant must be bypassed")
}

func TestNetworkDutyBypass_AuthzMsgExec_NonParticipant_NoBypass(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ctx = ctx.WithMinGasPrices(sdk.DecCoins{sdk.NewDecCoin("ngonka", math.NewInt(10))})
	dec := NetworkDutyFeeBypassDecorator{InferenceKeeper: &k, Codec: testMsgCodec(t), GasCap: 10_000_000, Priority: 500_000}

	inner, err := codectypes.NewAnyWithValue(&inferencetypes.MsgClaimRewards{Creator: testutil.Executor})
	require.NoError(t, err)
	exec := &authztypes.MsgExec{Grantee: testutil.Executor, Msgs: []*codectypes.Any{inner}}
	called, seen, err := runBypass(dec, ctx, exec)
	require.NoError(t, err)
	require.True(t, called)
	require.False(t, IsNetworkDutyBypassed(seen), "authz exec for a non-participant must NOT be bypassed")
}

// --- GonkaFeeChecker: non-participant duties are rejected, not free ---

func TestGonkaFeeChecker_NonParticipantDuty(t *testing.T) {
	execOf := func(t *testing.T, grantee string, inner sdk.Msg) sdk.Msg {
		t.Helper()
		anyMsg, err := codectypes.NewAnyWithValue(inner)
		require.NoError(t, err)
		return &authztypes.MsgExec{Grantee: grantee, Msgs: []*codectypes.Any{anyMsg}}
	}
	// testutil.Creator is registered as a participant; testutil.Executor is not.
	tests := []struct {
		name    string
		msgs    func(t *testing.T) []sdk.Msg
		wantErr error
	}{
		{
			name: "epoch duty from non-participant",
			msgs: func(*testing.T) []sdk.Msg {
				return []sdk.Msg{&inferencetypes.MsgClaimRewards{Creator: testutil.Executor}}
			},
			wantErr: sdkerrors.ErrUnauthorized,
		},
		{
			name: "bls duty from non-participant (group disabled)",
			msgs: func(*testing.T) []sdk.Msg {
				return []sdk.Msg{&blstypes.MsgSubmitDealerPart{Creator: testutil.Executor}}
			},
			wantErr: sdkerrors.ErrUnauthorized,
		},
		{
			name: "ungrouped duty from non-participant",
			msgs: func(*testing.T) []sdk.Msg {
				return []sdk.Msg{&inferencetypes.MsgSubmitPocBatch{Creator: testutil.Executor}}
			},
			wantErr: sdkerrors.ErrUnauthorized,
		},
		{
			name: "authz exec for non-participant",
			msgs: func(t *testing.T) []sdk.Msg {
				return []sdk.Msg{execOf(t, testutil.Executor, &inferencetypes.MsgSubmitSeed{Creator: testutil.Executor})}
			},
			wantErr: sdkerrors.ErrUnauthorized,
		},
		{
			name: "participant duty mixed with non-participant duty",
			msgs: func(*testing.T) []sdk.Msg {
				return []sdk.Msg{
					&inferencetypes.MsgSubmitSeed{Creator: testutil.Creator},
					&inferencetypes.MsgSubmitSeed{Creator: testutil.Executor},
				}
			},
			wantErr: sdkerrors.ErrUnauthorized,
		},
		{
			name: "duty from participant without bypass flag",
			msgs: func(*testing.T) []sdk.Msg {
				return []sdk.Msg{&inferencetypes.MsgClaimRewards{Creator: testutil.Creator}}
			},
			wantErr: nil,
		},
		{
			name: "authz exec for participant",
			msgs: func(t *testing.T) []sdk.Msg {
				return []sdk.Msg{execOf(t, testutil.Executor, &inferencetypes.MsgSubmitSeed{Creator: testutil.Creator})}
			},
			wantErr: nil,
		},
		{
			name: "nested authz exec for participant",
			msgs: func(t *testing.T) []sdk.Msg {
				inner := execOf(t, testutil.Executor, &inferencetypes.MsgSubmitSeed{Creator: testutil.Creator})
				return []sdk.Msg{execOf(t, testutil.Executor, inner)}
			},
			wantErr: sdkerrors.ErrInvalidRequest,
		},
		{
			name: "settle-escrow from non-participant settler",
			msgs: func(*testing.T) []sdk.Msg {
				return []sdk.Msg{&inferencetypes.MsgSettleDevshardEscrow{Settler: testutil.Executor}}
			},
			wantErr: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			k, ctx := keepertest.InferenceKeeper(t)
			require.NoError(t, k.Participants.Set(ctx, sdk.MustAccAddressFromBech32(testutil.Creator),
				inferencetypes.Participant{Index: testutil.Creator, Address: testutil.Creator, Weight: -1}))
			require.NoError(t, k.SetEffectiveEpochIndex(ctx, dutyTestEpoch))
			require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(dutyTestEpoch, sdk.MustAccAddressFromBech32(testutil.Creator))))

			_, _, err := GonkaFeeChecker(&k, testMsgCodec(t))(ctx, testFeeTx{msgs: tc.msgs(t), fee: sdk.Coins{}, gas: 100_000})
			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

// End to end through the decorator and the checker: a zero-fee duty tx from a
// non-participant is denied the bypass and then rejected by the fee checker.
func TestNetworkDutyBypass_NonParticipant_RejectedByFeeChecker(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	dec := NetworkDutyFeeBypassDecorator{InferenceKeeper: &k, Codec: testMsgCodec(t), GasCap: 10_000_000, Priority: 500_000}
	tx := testFeeTx{msgs: []sdk.Msg{&blstypes.MsgSubmitDealerPart{Creator: testutil.Executor}}, fee: sdk.Coins{}, gas: 100_000}

	_, err := dec.AnteHandle(ctx, tx, false, func(c sdk.Context, tx sdk.Tx, _ bool) (sdk.Context, error) {
		_, _, err := GonkaFeeChecker(&k, testMsgCodec(t))(c, tx)
		return c, err
	})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
}

// The participant check must not consume gas: metering it would change gas_used
// of every legitimate duty tx and split consensus with nodes that lack the check.
func TestNetworkDutyParticipantCheck_ConsumesNoGas(t *testing.T) {
	tests := []struct {
		name    string
		creator string
	}{
		{name: "participant", creator: testutil.Creator},
		{name: "non-participant", creator: testutil.Executor},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			k, ctx := keepertest.InferenceKeeper(t)
			require.NoError(t, k.Participants.Set(ctx, sdk.MustAccAddressFromBech32(testutil.Creator),
				inferencetypes.Participant{Index: testutil.Creator, Address: testutil.Creator, Weight: -1}))
			require.NoError(t, k.SetEffectiveEpochIndex(ctx, dutyTestEpoch))
			require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(dutyTestEpoch, sdk.MustAccAddressFromBech32(testutil.Creator))))
			ctx = ctx.WithGasMeter(storetypes.NewGasMeter(1_000_000))
			msg := &inferencetypes.MsgClaimRewards{Creator: tc.creator}
			cdc := testMsgCodec(t)

			dec := NetworkDutyFeeBypassDecorator{InferenceKeeper: &k, Codec: cdc, GasCap: 10_000_000, Priority: 500_000}
			_, _, err := runBypass(dec, ctx, msg)
			require.NoError(t, err)
			require.Zero(t, ctx.GasMeter().GasConsumed(), "bypass decorator must not meter the participant lookup")

			_ = rejectNonParticipantDuties(ctx, &k, cdc, []sdk.Msg{msg}) // outcome covered elsewhere; only gas matters here
			require.Zero(t, ctx.GasMeter().GasConsumed(), "fee checker must not meter the participant lookup")
		})
	}
}

func dutyActor() sdk.AccAddress { return sdk.AccAddress([]byte("duty-actor-000000000")) }

const dutyTestEpoch = uint64(400)

func registeredDutyKeeper(t *testing.T, actor sdk.AccAddress) (*inferencemodulekeeper.Keeper, sdk.Context) {
	t.Helper()
	k, ctx := registeredInactiveDutyKeeper(t, actor)
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(dutyTestEpoch, actor)))
	return k, ctx
}

// registeredInactiveDutyKeeper registers actor without making it active in any
// epoch. Registration is open and free, so any account can reach this state.
func registeredInactiveDutyKeeper(t *testing.T, actor sdk.AccAddress) (*inferencemodulekeeper.Keeper, sdk.Context) {
	t.Helper()
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.Participants.Set(ctx, actor, inferencetypes.Participant{
		Index:   actor.String(),
		Address: actor.String(),
	}))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, dutyTestEpoch))
	return &k, ctx.WithMinGasPrices(sdk.DecCoins{sdk.NewDecCoin("ngonka", math.NewInt(10))})
}

// TestNetworkDutyBypass_ClaimRewardsRequiresActiveEpoch: the fee waiver for
// MsgClaimRewards follows the same Active | PreviousActive check as
// NetworkDutySignerDecorator. The waiver is also consulted in DeliverTx, where
// the signer decorator does not run, so the two layers must agree.
func TestNetworkDutyBypass_ClaimRewardsRequiresActiveEpoch(t *testing.T) {
	actor := dutyActor()
	cases := []struct {
		name      string
		active    []uint64
		wantClaim bool
	}{
		{name: "registered only", wantClaim: false},
		{name: "active current epoch", active: []uint64{dutyTestEpoch}, wantClaim: true},
		{name: "active previous epoch", active: []uint64{dutyTestEpoch - 1}, wantClaim: true},
		{name: "active two epochs ago", active: []uint64{dutyTestEpoch - 2}, wantClaim: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Build bech32 strings only after the keeper fixture has set the
			// gonka prefix: AccAddress.String() caches its first result.
			ik, ctx := registeredInactiveDutyKeeper(t, actor)
			for _, epoch := range tc.active {
				require.NoError(t, ik.ActiveParticipantsSet.Set(ctx, collections.Join(epoch, actor)))
			}
			claim := &inferencetypes.MsgClaimRewards{Creator: actor.String()}
			seed := &inferencetypes.MsgSubmitSeed{Creator: actor.String()}

			dec := NetworkDutyFeeBypassDecorator{InferenceKeeper: ik, Codec: testMsgCodec(t)}
			for _, msg := range []sdk.Msg{claim, seed} {
				_, seen, err := runBypass(dec, ctx, msg)
				require.NoError(t, err)
				require.Equal(t, msg == seed || tc.wantClaim, IsNetworkDutyBypassed(seen))
			}
		})
	}
}
