package app_test

import (
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	authz "github.com/cosmos/cosmos-sdk/x/authz"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/cosmos/cosmos-sdk/x/group"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/app"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

func markWarmKeyParticipant(t *testing.T, testApp *app.App, ctx sdk.Context, addr sdk.AccAddress) {
	t.Helper()
	epoch, err := testApp.InferenceKeeper.EffectiveEpochIndex.Get(ctx)
	require.NoError(t, err)
	require.NoError(t, testApp.InferenceKeeper.ActiveParticipantsSet.Set(ctx, collections.Join(epoch, addr)))
}

func TestWarmKeyLogAuthzGenesisFarFutureExpiry(t *testing.T) {
	testApp := createTestApp(t)
	ctx := warmKeyCtx(testApp)
	granter := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	grantee := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	expires := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	grant, err := authz.NewMsgGrant(granter, grantee, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), &expires)
	require.NoError(t, err)
	markWarmKeyParticipant(t, testApp, ctx, granter)
	testApp.AuthzKeeper.InitGenesis(ctx, authz.NewGenesisState([]authz.GrantAuthorization{{
		Granter: granter.String(), Grantee: grantee.String(),
		Authorization: grant.Grant.Authorization, Expiration: &expires,
	}}))

	entries, err := testApp.InferenceKeeper.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, int64(math.MaxInt64), entries[0].ExpiresAtUnix)
	_, storedExpiry := testApp.AuthzKeeper.GetAuthorization(ctx, grantee, granter, inferencetypes.WarmKeyGrantMarkerTypeURL)
	require.Equal(t, &expires, storedExpiry)
}

func TestWarmKeyLogFollowsAuthzWrites(t *testing.T) {
	testApp := createTestApp(t)
	adminKey := secp256k1.GenPrivKey()
	admin := sdk.AccAddress(adminKey.PubKey().Address())
	granterKey := secp256k1.GenPrivKey()
	granter := sdk.AccAddress(granterKey.PubKey().Address())
	ctx := warmKeyCtx(testApp)
	fundAccount(t, ctx, testApp, admin, adminKey.PubKey())
	fundAccount(t, ctx, testApp, granter, granterKey.PubKey())
	policy := warmKeyGroupPolicy(t, testApp, ctx, admin)
	markWarmKeyParticipant(t, testApp, ctx, granter)
	markWarmKeyParticipant(t, testApp, ctx, policy)
	commitWarmKeyBlock(t, testApp, time.Now().UTC())

	t.Run("transaction grant replace and revoke", func(t *testing.T) {
		grantee := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
		expires := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
		grant, err := authz.NewMsgGrant(granter, grantee, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), &expires)
		require.NoError(t, err)
		other, err := authz.NewMsgGrant(granter, grantee, authz.NewGenericAuthorization("/cosmos.bank.v1beta1.MsgSend"), nil)
		require.NoError(t, err)
		deliverWarmKeyTx(t, testApp, granter, granterKey, time.Now().UTC(), grant, other)

		entries := warmKeyEntries(t, testApp, granter)
		require.Len(t, entries, 1)
		require.Equal(t, grantee.String(), entries[0].Grantee)
		require.Equal(t, int64(math.MaxInt64), entries[0].ExpiresAtUnix)
		_, storedExpiry := testApp.AuthzKeeper.GetAuthorization(warmKeyCtx(testApp), grantee, granter, inferencetypes.WarmKeyGrantMarkerTypeURL)
		require.Equal(t, &expires, storedExpiry)
		require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[0].End)

		again, err := authz.NewMsgGrant(granter, grantee, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), nil)
		require.NoError(t, err)
		deliverWarmKeyTx(t, testApp, granter, granterKey, time.Now().UTC(), again)
		entries = warmKeyEntries(t, testApp, granter)
		require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED, entries[0].End)
		require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[1].End)

		revoke := authz.NewMsgRevoke(granter, grantee, inferencetypes.WarmKeyGrantMarkerTypeURL)
		deliverWarmKeyTx(t, testApp, granter, granterKey, time.Now().UTC(), &revoke)
		entries = warmKeyEntries(t, testApp, granter)
		require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED, entries[1].End)
		require.Nil(t, warmKeyAuth(t, testApp, grantee, granter))
	})

	t.Run("msg exec", func(t *testing.T) {
		grantee := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
		grant, err := authz.NewMsgGrant(granter, grantee, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), nil)
		require.NoError(t, err)
		exec := authz.NewMsgExec(granter, []sdk.Msg{grant})
		got := deliverWarmKeyTx(t, testApp, granter, granterKey, time.Now().UTC(), &exec)
		require.True(t, hasABCIEvent(got.Events, "warm_key_granted"))
		entries := warmKeyEntries(t, testApp, granter)
		require.Equal(t, grantee.String(), entries[len(entries)-1].Grantee)
	})

	t.Run("group exec try", func(t *testing.T) {
		grantee := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
		grant, err := authz.NewMsgGrant(policy, grantee, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), nil)
		require.NoError(t, err)
		prop := warmKeyProposal(t, policy, admin, group.Exec_EXEC_TRY, grant)
		got := deliverWarmKeyTx(t, testApp, admin, adminKey, time.Now().UTC(), prop)
		require.True(t, hasABCIEvent(got.Events, "warm_key_granted"))
		require.NotNil(t, warmKeyAuth(t, testApp, grantee, policy))
		entries := warmKeyEntries(t, testApp, policy)
		require.Len(t, entries, 1)
		require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[0].End)
	})

	t.Run("group exec in its own transaction", func(t *testing.T) {
		entries := warmKeyEntries(t, testApp, policy)
		require.Len(t, entries, 1)
		grantee, err := sdk.AccAddressFromBech32(entries[0].Grantee)
		require.NoError(t, err)
		revoke := authz.NewMsgRevoke(policy, grantee, inferencetypes.WarmKeyGrantMarkerTypeURL)
		prop := warmKeyProposal(t, policy, admin, group.Exec_EXEC_UNSPECIFIED, &revoke)
		resp, err := testApp.GroupKeeper.SubmitProposal(warmKeyCtx(testApp), prop)
		require.NoError(t, err)
		_, err = testApp.GroupKeeper.Vote(warmKeyCtx(testApp), &group.MsgVote{
			ProposalId: resp.ProposalId,
			Voter:      admin.String(),
			Option:     group.VOTE_OPTION_YES,
		})
		require.NoError(t, err)
		commitWarmKeyBlock(t, testApp, time.Now().UTC())

		deliverWarmKeyTx(t, testApp, admin, adminKey, time.Now().UTC(), &group.MsgExec{
			ProposalId: resp.ProposalId,
			Executor:   admin.String(),
		})
		require.Nil(t, warmKeyAuth(t, testApp, grantee, policy))
		entries = warmKeyEntries(t, testApp, policy)
		require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED, entries[0].End)
	})

	t.Run("failed group execution leaves the log unchanged", func(t *testing.T) {
		grantee := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
		grant, err := authz.NewMsgGrant(policy, grantee, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), nil)
		require.NoError(t, err)
		missing := authz.NewMsgRevoke(policy, grantee, "/cosmos.bank.v1beta1.MsgSend")
		prop := warmKeyProposal(t, policy, admin, group.Exec_EXEC_UNSPECIFIED, grant, &missing)
		resp, err := testApp.GroupKeeper.SubmitProposal(warmKeyCtx(testApp), prop)
		require.NoError(t, err)
		_, err = testApp.GroupKeeper.Vote(warmKeyCtx(testApp), &group.MsgVote{
			ProposalId: resp.ProposalId,
			Voter:      admin.String(),
			Option:     group.VOTE_OPTION_YES,
		})
		require.NoError(t, err)
		commitWarmKeyBlock(t, testApp, time.Now().UTC())

		before := len(warmKeyEntries(t, testApp, policy))
		deliverWarmKeyTx(t, testApp, admin, adminKey, time.Now().UTC(), &group.MsgExec{
			ProposalId: resp.ProposalId,
			Executor:   admin.String(),
		})
		stored, err := testApp.GroupKeeper.Proposal(warmKeyCtx(testApp), &group.QueryProposalRequest{ProposalId: resp.ProposalId})
		require.NoError(t, err)
		require.Equal(t, group.PROPOSAL_EXECUTOR_RESULT_FAILURE, stored.Proposal.ExecutorResult)
		require.Nil(t, warmKeyAuth(t, testApp, grantee, policy))
		require.Len(t, warmKeyEntries(t, testApp, policy), before)
	})

	t.Run("gov module account through the message router", func(t *testing.T) {
		grantee := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
		govAddr := authtypes.NewModuleAddress(govtypes.ModuleName)
		markWarmKeyParticipant(t, testApp, warmKeyCtx(testApp), govAddr)
		grant, err := authz.NewMsgGrant(govAddr, grantee, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), nil)
		require.NoError(t, err)
		handler := testApp.MsgServiceRouter().Handler(grant)
		require.NotNil(t, handler)
		_, err = handler(warmKeyCtx(testApp), grant)
		require.NoError(t, err)
		require.NotNil(t, warmKeyAuth(t, testApp, grantee, govAddr))
		entries := warmKeyEntries(t, testApp, govAddr)
		require.Len(t, entries, 1)
		require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[0].End)
	})

	t.Run("expiry deletes the authz grant and does not end the log", func(t *testing.T) {
		grantee := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
		expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
		grant, err := authz.NewMsgGrant(granter, grantee, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), &expires)
		require.NoError(t, err)
		deliverWarmKeyTx(t, testApp, granter, granterKey, time.Now().UTC(), grant)
		require.NotNil(t, warmKeyAuth(t, testApp, grantee, granter))
		resp := commitWarmKeyBlock(t, testApp, expires.Add(time.Second))
		require.False(t, hasABCIEvent(resp.Events, "warm_key_revoked"))
		require.Nil(t, warmKeyAuth(t, testApp, grantee, granter))
		var ended inferencetypes.WarmKeyLogEntry
		for _, entry := range warmKeyEntries(t, testApp, granter) {
			if entry.Grantee == grantee.String() && entry.ExpiresAtUnix == expires.UnixNano() {
				ended = entry
			}
		}
		require.Equal(t, expires.UnixNano(), ended.ExpiresAtUnix)
		require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, ended.End)
	})

	t.Run("direct save and delete grant", func(t *testing.T) {
		holderKey := secp256k1.GenPrivKey()
		holder := sdk.AccAddress(holderKey.PubKey().Address())
		grantee := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
		ctx := warmKeyCtx(testApp)
		markWarmKeyParticipant(t, testApp, ctx, holder)
		// Authz uses distinct keys for these URLs. Only the routed one is a marker.
		slashless := strings.TrimPrefix(inferencetypes.WarmKeyGrantMarkerTypeURL, "/")
		require.Nil(t, testApp.MsgServiceRouter().HandlerByTypeURL(slashless))
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, grantee, holder, authz.NewGenericAuthorization(slashless), nil))
		require.Empty(t, warmKeyEntries(t, testApp, holder))
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, grantee, holder, authz.NewGenericAuthorization("/cosmos.bank.v1beta1.MsgSend"), nil))
		require.Empty(t, warmKeyEntries(t, testApp, holder))
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, grantee, holder, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), nil))
		entries := warmKeyEntries(t, testApp, holder)
		require.Len(t, entries, 1)
		require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[0].End)

		require.NoError(t, testApp.AuthzKeeper.DeleteGrant(ctx, grantee, holder, inferencetypes.WarmKeyGrantMarkerTypeURL))
		entries = warmKeyEntries(t, testApp, holder)
		require.Len(t, entries, 1)
		require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED, entries[0].End)
	})
}

func warmKeyGroupPolicy(t *testing.T, testApp *app.App, ctx sdk.Context, admin sdk.AccAddress) sdk.AccAddress {
	t.Helper()
	msg := &group.MsgCreateGroupWithPolicy{
		Admin: admin.String(),
		Members: []group.MemberRequest{{
			Address: admin.String(),
			Weight:  "1",
		}},
	}
	require.NoError(t, msg.SetDecisionPolicy(group.NewThresholdDecisionPolicy("1", time.Hour, 0)))
	resp, err := testApp.GroupKeeper.CreateGroupWithPolicy(ctx, msg)
	require.NoError(t, err)
	return sdk.MustAccAddressFromBech32(resp.GroupPolicyAddress)
}

func warmKeyProposal(t *testing.T, policy, proposer sdk.AccAddress, exec group.Exec, msgs ...sdk.Msg) *group.MsgSubmitProposal {
	t.Helper()
	prop := &group.MsgSubmitProposal{
		GroupPolicyAddress: policy.String(),
		Proposers:          []string{proposer.String()},
		Exec:               exec,
		Title:              "warm key",
		Summary:            "warm key",
	}
	require.NoError(t, prop.SetMsgs(msgs))
	return prop
}

func deliverWarmKeyTx(t *testing.T, testApp *app.App, signer sdk.AccAddress, priv cryptotypes.PrivKey, at time.Time, msgs ...sdk.Msg) *abci.ExecTxResult {
	t.Helper()
	acc := testApp.AccountKeeper.GetAccount(testApp.NewContext(true), signer)
	require.NotNil(t, acc)
	tx, err := simtestutil.GenSignedMockTx(
		rand.New(rand.NewSource(1)),
		testApp.TxConfig(),
		msgs,
		sdk.NewCoins(sdk.NewCoin(inferencetypes.BaseCoin, sdkmath.NewInt(warmKeyTestGas))),
		warmKeyTestGas,
		TallyTestChainID,
		[]uint64{acc.GetAccountNumber()},
		[]uint64{acc.GetSequence()},
		priv,
	)
	require.NoError(t, err)
	bz, err := testApp.TxConfig().TxEncoder()(tx)
	require.NoError(t, err)
	resp, err := testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: testApp.LastBlockHeight() + 1,
		Time:   at,
		Txs:    [][]byte{bz},
	})
	require.NoError(t, err)
	require.NotEmpty(t, resp.TxResults)
	require.Equal(t, uint32(0), resp.TxResults[0].Code, resp.TxResults[0].Log)
	_, err = testApp.Commit()
	require.NoError(t, err)
	return resp.TxResults[0]
}

func commitWarmKeyBlock(t *testing.T, testApp *app.App, at time.Time) *abci.ResponseFinalizeBlock {
	t.Helper()
	resp, err := testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: testApp.LastBlockHeight() + 1,
		Time:   at,
	})
	require.NoError(t, err)
	_, err = testApp.Commit()
	require.NoError(t, err)
	return resp
}

func warmKeyCtx(testApp *app.App) sdk.Context {
	return testApp.NewUncachedContext(false, cmtproto.Header{
		Height:  testApp.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    time.Now().UTC(),
	})
}

func warmKeyEntries(t *testing.T, testApp *app.App, granter sdk.AccAddress) []inferencetypes.WarmKeyLogEntry {
	t.Helper()
	entries, err := testApp.InferenceKeeper.WarmKeyLogEntries(warmKeyCtx(testApp), granter)
	require.NoError(t, err)
	return entries
}

func warmKeyAuth(t *testing.T, testApp *app.App, grantee, granter sdk.AccAddress) authz.Authorization {
	t.Helper()
	auth, _ := testApp.AuthzKeeper.GetAuthorization(warmKeyCtx(testApp), grantee, granter, inferencetypes.WarmKeyGrantMarkerTypeURL)
	return auth
}

func hasABCIEvent(events []abci.Event, typ string) bool {
	for _, ev := range events {
		if ev.Type == typ {
			return true
		}
	}
	return false
}

func TestWarmKeyLogParticipantLifecycle(t *testing.T) {
	testApp := createTestApp(t)
	k := testApp.InferenceKeeper
	ctx := warmKeyCtx(testApp).WithBlockHeight(100).WithEventManager(sdk.NewEventManager())
	owner := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	first := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	second := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	marker := inferencetypes.WarmKeyGrantMarkerTypeURL
	save := func(key sdk.AccAddress) {
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, key, owner, authz.NewGenericAuthorization(marker), nil))
	}
	entries := func() []inferencetypes.WarmKeyLogEntry {
		log, err := k.WarmKeyLogEntries(ctx, owner)
		require.NoError(t, err)
		return log
	}
	epoch, err := k.EffectiveEpochIndex.Get(ctx)
	require.NoError(t, err)
	save(first)
	require.Empty(t, entries())
	hasID, err := k.WarmKeyLogNextID.Has(ctx, owner)
	require.NoError(t, err)
	require.False(t, hasID)
	for _, ev := range ctx.EventManager().Events() {
		require.NotEqual(t, "warm_key_granted", ev.Type)
	}

	// Selection backfills grants. A grant between selection and activation
	// must also be followed, even if the participant stays for many epochs.
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(epoch+1, owner)))
	n, err := k.SeedNewWarmKeys(ctx, epoch)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	ctx = ctx.WithBlockHeight(101)
	save(second)
	require.Len(t, entries(), 2)

	// The next epoch still follows grants: leftover escrows from the epoch
	// the participant just left can stay open until settlement.
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, epoch+2))
	ctx = ctx.WithBlockHeight(120)
	require.NoError(t, testApp.AuthzKeeper.DeleteGrant(ctx, first, owner, marker))
	save(second)
	log := entries()
	require.Len(t, log, 3)
	require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED, log[0].End)
	require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED, log[1].End)
	require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, log[2].End)
	require.Equal(t, second.String(), log[2].Grantee)

	// Two epochs after the last selection, replacement still ends the live
	// entry and does not record a new one.
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, epoch+3))
	ctx = ctx.WithBlockHeight(130)
	save(second)
	log = entries()
	require.Len(t, log, 3)
	require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED, log[2].End)

	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(epoch+4, owner)))
	n, err = k.SeedNewWarmKeys(ctx, epoch+3)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	log = entries()
	require.Len(t, log, 4)
	require.Equal(t, second.String(), log[3].Grantee)
	require.Equal(t, uint64(4), log[3].Id)
}

func TestWarmKeyFreshGrantSkipsLiveIndex(t *testing.T) {
	testApp := createTestApp(t)
	k := testApp.InferenceKeeper
	ctx := warmKeyCtx(testApp).WithBlockHeight(100)
	owner := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	key := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	marker := authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL)
	markWarmKeyParticipant(t, testApp, ctx, owner)

	// Count Get and Has calls without charging for bytes or writes.
	save := func(ctx sdk.Context) uint64 {
		t.Helper()
		metered := ctx.WithKVGasConfig(storetypes.GasConfig{ReadCostFlat: 1, HasCost: 1}).
			WithGasMeter(storetypes.NewInfiniteGasMeter())
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(metered, key, owner, marker, nil))
		return metered.GasMeter().GasConsumed()
	}
	// The SDK reads the grant. Inference reads epoch, membership and next ID.
	const freshReads = uint64(4)
	first, _ := ctx.CacheContext()
	require.Equal(t, freshReads, save(first))
	expires := ctx.BlockTime().Add(time.Hour)
	require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, key, owner, marker, &expires))
	ctx = ctx.WithBlockHeight(101).WithBlockTime(expires.Add(time.Second))
	require.NoError(t, testApp.AuthzKeeper.DequeueAndDeleteExpiredGrants(ctx, 0))
	ctx = ctx.WithEventManager(sdk.NewEventManager())
	require.Equal(t, freshReads, save(ctx))
	log, err := k.WarmKeyLogEntries(ctx, owner)
	require.NoError(t, err)
	require.Len(t, log, 2)
	require.Equal(t, expires.UnixNano(), log[0].ExpiresAtUnix)
	require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, log[0].End)
	id, err := k.WarmKeyLive.Get(ctx, collections.Join(owner, key))
	require.NoError(t, err)
	require.Equal(t, log[1].Id, id)
	for _, ev := range ctx.EventManager().Events() {
		require.NotEqual(t, "warm_key_revoked", ev.Type)
	}
	require.Equal(t, freshReads+2, save(ctx), "replacement also reads the index and previous entry")
}

func TestWarmKeyRegrantAfterExpiryInPreviousEpoch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		prune bool
	}{
		{"expired grant still stored", false},
		{"expired grant pruned", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testApp := createTestApp(t)
			k := testApp.InferenceKeeper
			ctx := warmKeyCtx(testApp).WithBlockHeight(100)
			owner := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
			key := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
			marker := authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL)
			markWarmKeyParticipant(t, testApp, ctx, owner)
			expires := ctx.BlockTime().Add(time.Hour)
			require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, key, owner, marker, &expires))

			epoch, err := k.EffectiveEpochIndex.Get(ctx)
			require.NoError(t, err)
			require.NoError(t, k.SetEffectiveEpochIndex(ctx, epoch+1))
			ctx = ctx.WithBlockHeight(101).WithBlockTime(expires.Add(time.Second))
			if tc.prune {
				require.NoError(t, testApp.AuthzKeeper.DequeueAndDeleteExpiredGrants(ctx, 0))
			}
			ctx = ctx.WithEventManager(sdk.NewEventManager())
			require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, key, owner, marker, nil))
			require.True(t, hasSDKEvent(ctx.EventManager().Events(), "warm_key_granted"))
			for _, ev := range ctx.EventManager().Events() {
				require.NotEqual(t, "warm_key_revoked", ev.Type)
			}
			log, err := k.WarmKeyLogEntries(ctx, owner)
			require.NoError(t, err)
			require.Len(t, log, 2)
			require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, log[0].End)
			require.Equal(t, expires.UnixNano(), log[0].ExpiresAtUnix)
			require.Equal(t, int64(101), log[1].GrantedAtHeight)
			require.Zero(t, log[1].ExpiresAtUnix)
			require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, log[1].End)
			id, err := k.WarmKeyLive.Get(ctx, collections.Join(owner, key))
			require.NoError(t, err)
			require.Equal(t, log[1].Id, id)

			if tc.prune {
				t.Run("revoke while previous epoch still tracked", func(t *testing.T) {
					revokeCtx, _ := ctx.CacheContext()
					require.NoError(t, testApp.AuthzKeeper.DeleteGrant(revokeCtx, key, owner, marker.MsgTypeURL()))
					found, err := k.WarmKeyLive.Has(revokeCtx, collections.Join(owner, key))
					require.NoError(t, err)
					require.False(t, found)
					after, err := k.WarmKeyLogEntries(revokeCtx, owner)
					require.NoError(t, err)
					require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED, after[1].End)
				})
			}

			ctx = ctx.WithBlockHeight(102)
			require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(epoch+2, owner)))
			n, err := k.SeedNewWarmKeys(ctx, epoch+1)
			require.NoError(t, err)
			require.Zero(t, n)
			log, err = k.WarmKeyLogEntries(ctx, owner)
			require.NoError(t, err)
			require.Len(t, log, 2)
			require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, log[1].End)
		})
	}
}

func hasSDKEvent(events []sdk.Event, typ string) bool {
	for _, ev := range events {
		if ev.Type == typ {
			return true
		}
	}
	return false
}
