package v0_2_17_test

import (
	"testing"
	"time"

	"cosmossdk.io/log"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/server"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/group"
	icahosttypes "github.com/cosmos/ibc-go/v8/modules/apps/27-interchain-accounts/host/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/app"
	"github.com/productscience/inference/app/upgrades/v0_2_17"
	"github.com/productscience/inference/x/inference/epochgroup"
	inferencemodule "github.com/productscience/inference/x/inference/module"
)

// These tests run the two route steps against the real app: its message
// router, circuit breaker, group keeper and interchain account host. The
// fakes in ante_bypass_routes_test.go cannot show that the router refuses a
// disabled message or that epoch groups still work.

const (
	routesTestChainID       = "v0217-routes-test"
	circuitBreakerRejection = "circuit breaker disables execution"
)

// newRoutesTestApp builds the app on an empty in-memory store. No genesis is
// run: the tests write the state they read.
func newRoutesTestApp(t *testing.T) (*app.App, sdk.Context) {
	t.Helper()

	// More than one app is built in this test process.
	inferencemodule.IgnoreDuplicateDenomRegistration = true

	config := sdk.GetConfig()
	config.SetBech32PrefixForAccount("gonka", "gonkapub")
	config.SetBech32PrefixForValidator("gonkavaloper", "gonkavaloperpub")
	config.SetBech32PrefixForConsensusNode("gonkavalcons", "gonkavalconspub")

	appOptions := make(simtestutil.AppOptionsMap, 0)
	appOptions[flags.FlagHome] = t.TempDir()
	appOptions[server.FlagInvCheckPeriod] = uint(0)

	testApp, err := app.New(
		log.NewNopLogger(), dbm.NewMemDB(), nil, true, appOptions, []wasmkeeper.Option(nil),
		baseapp.SetChainID(routesTestChainID),
	)
	require.NoError(t, err)

	ctx := testApp.BaseApp.NewUncachedContext(false, cmtproto.Header{
		ChainID: routesTestChainID, Height: 100, Time: time.Unix(1_700_000_000, 0),
	})
	return testApp, ctx
}

// The upgrade disables x/group proposals. The message router must then refuse
// them on every route, and the inference module must still be able to build an
// epoch group, which it does through direct keeper calls.
func TestDisableGroupProposals_RouterRefusesAndEpochGroupsWork(t *testing.T) {
	testApp, ctx := newRoutesTestApp(t)
	router := testApp.MsgServiceRouter()

	member := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address()).String()
	createMsg := &group.MsgCreateGroupWithPolicy{
		Admin:   member,
		Members: []group.MemberRequest{{Address: member, Weight: "1"}},
	}
	require.NoError(t, createMsg.SetDecisionPolicy(group.NewPercentageDecisionPolicy("0.50", time.Minute, 0)))
	created, err := testApp.GroupKeeper.CreateGroupWithPolicy(ctx, createMsg)
	require.NoError(t, err)

	submit := &group.MsgSubmitProposal{
		GroupPolicyAddress: created.GroupPolicyAddress,
		Proposers:          []string{member},
		Title:              "t",
		Summary:            "s",
	}

	// Before the upgrade step a proposal goes through the router.
	res, err := router.Handler(submit)(ctx, submit)
	require.NoError(t, err)
	var submitted group.MsgSubmitProposalResponse
	require.NoError(t, submitted.Unmarshal(res.MsgResponses[0].Value))

	require.NoError(t, v0_2_17.DisableGroupProposals(ctx, testApp.CircuitBreakerKeeper.DisableList))

	for _, msg := range []sdk.Msg{
		submit,
		&group.MsgVote{ProposalId: submitted.ProposalId, Voter: member, Option: group.VOTE_OPTION_YES, Exec: group.Exec_EXEC_TRY},
		&group.MsgExec{ProposalId: submitted.ProposalId, Executor: member},
	} {
		_, err := router.Handler(msg)(ctx, msg)
		require.ErrorContains(t, err, circuitBreakerRejection, sdk.MsgTypeURL(msg))
	}

	// A group message that is not on the list still runs through the router.
	metadata := &group.MsgUpdateGroupMetadata{Admin: member, GroupId: created.GroupId, Metadata: "m"}
	_, err = router.Handler(metadata)(ctx, metadata)
	require.NoError(t, err)

	// The inference module's own epoch group code, with proposals disabled.
	epochGroup, err := testApp.InferenceKeeper.CreateEpochGroup(ctx, 100, 7)
	require.NoError(t, err)
	require.NoError(t, epochGroup.CreateGroup(ctx))
	require.NotZero(t, epochGroup.GroupData.EpochGroupId)
	require.NotEmpty(t, epochGroup.GroupData.EpochPolicy)

	require.NoError(t, epochGroup.AddMember(ctx, epochgroup.EpochMember{Address: member, Weight: 10}))
	members, err := epochGroup.GetGroupMembers(ctx)
	require.NoError(t, err)
	require.Len(t, members, 1)
	require.Equal(t, member, members[0].Member.Address)
}

// The upgrade replaces the interchain account host's "*" allow list in the
// real host keeper and keeps host_enabled.
func TestRestrictICAHostMessages_WritesHostParams(t *testing.T) {
	testApp, ctx := newRoutesTestApp(t)

	// Mainnet state before the upgrade.
	testApp.ICAHostKeeper.SetParams(ctx, icahosttypes.NewParams(true, []string{"*"}))

	require.NoError(t, v0_2_17.RestrictICAHostMessages(ctx, &testApp.ICAHostKeeper))

	after := testApp.ICAHostKeeper.GetParams(ctx)
	require.True(t, after.HostEnabled)
	require.Equal(t, v0_2_17.ICAHostAllowMessages, after.AllowMessages)
}
