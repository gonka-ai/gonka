package app

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/api"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/registry"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
	"devshard/user"
)

type delayedFinishClient struct {
	user.InProcessClient
	replyReady chan<- *host.HostResponse
	release    <-chan struct{}
	change     func(*host.HostResponse)
}

func (c delayedFinishClient) Send(ctx context.Context, req host.HostRequest, w io.Writer, receipt func(*host.HostResponse)) (*host.HostResponse, error) {
	reply, err := c.InProcessClient.Send(ctx, req, w, receipt)
	if err != nil || req.Payload == nil {
		return reply, err
	}
	c.replyReady <- reply
	select {
	case <-c.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if c.change != nil {
		changed := *reply
		c.change(&changed)
		return &changed, nil
	}
	return reply, nil
}

func TestGatewayChecksALateFinishOnADiffReadFromSQLite(t *testing.T) {
	t.Run("matching root admits the finish", func(t *testing.T) {
		testGatewayLateFinishFromSQLite(t, nil, nil)
	})
	t.Run("different root rejects the reply", func(t *testing.T) {
		testGatewayLateFinishFromSQLite(t, func(reply *host.HostResponse) {
			reply.StateHash = make([]byte, len(reply.StateHash))
		}, engine.ErrStateRootDivergence)
	})
	t.Run("matching root does not authorize an altered finish", func(t *testing.T) {
		testGatewayLateFinishFromSQLite(t, func(reply *host.HostResponse) {
			reply.Mempool = append([]*types.DevshardTx(nil), reply.Mempool...)
			for i, tx := range reply.Mempool {
				if tx.GetFinishInference() != nil {
					reply.Mempool[i] = proto.CloneOf(tx)
					reply.Mempool[i].GetFinishInference().OutputTokens++
				}
			}
		}, nil)
	})
}

func testGatewayLateFinishFromSQLite(t *testing.T, change func(*host.HostResponse), wantErr error) {
	t.Helper()
	const escrowID, balance = "107", 1 << 30
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	creator := testutil.MustGenerateKey(t)
	signers := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	group := testutil.MakeGroup(signers)
	cfg := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	oracle := host.StaticTipOracle(100)
	header, err := oracle.Latest(ctx)
	require.NoError(t, err)
	headerTimes := headertime.New()
	headerTimes.Observe(header, headertime.OriginChain, true)
	replyReady, releaseReply := make(chan *host.HostResponse, 1), make(chan struct{})
	clients := make([]user.HostClient, len(group))
	nodes := make([]*host.Host, len(group))
	for slot, signer := range signers {
		machine := statetest.MustStateMachine(t, escrowID, cfg, group, balance, creator.Address(), verifier,
			state.WithVersion("v7"), state.WithHeaderTimes(headerTimes))
		node, err := host.NewHost(machine, signer, stub.NewInferenceEngine(), escrowID, group, nil,
			host.WithGrace(100), host.WithChainOracle(oracle))
		require.NoError(t, err)
		t.Cleanup(node.Close)
		nodes[slot] = node
		clients[slot] = delayedFinishClient{
			InProcessClient: user.InProcessClient{Host: node}, replyReady: replyReady,
			release: releaseReply, change: change,
		}
	}
	db, err := storage.NewSQLite(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.CreateSession(storage.CreateSessionParams{
		EscrowID: escrowID, Version: "v7", CreatorAddr: creator.Address(), Config: cfg, Group: group, InitialBalance: balance,
	}))
	machine, err := state.NewStateMachine(escrowID, cfg, group, balance, creator.Address(), verifier, db,
		state.WithVersion("v7"), state.WithHeaderTimes(headerTimes))
	require.NoError(t, err)
	session, err := user.NewSession(machine, creator, escrowID, group, clients, verifier,
		user.WithStorage(db), user.WithDisableHeightSyncHeartbeat(true))
	require.NoError(t, err)
	escrows := registry.New(registry.Deps{ServingSessions: opening(registry.NewSessionHandle(session, machine))})
	t.Cleanup(func() { require.NoError(t, escrows.Close()) })
	escrows.ShareChainMaxNonce(10_000)
	require.NoError(t, escrows.Add(ctx, escrowID, "llama"))
	require.NoError(t, session.DriveTimeoutFloor(ctx))
	params := journalTestParams()
	params.StartedAt = time.Now().Unix()
	prepared, err := session.PrepareInference(ctx, params)
	require.NoError(t, err)
	target, releaseTarget, held := api.NewSessions(escrows).Target(escrowID)
	require.True(t, held)
	defer releaseTarget()
	result := make(chan error, 1)
	go func() {
		resp, err := target.Send(ctx, prepared, io.Discard, nil)
		if resp != nil {
			resp.ReleaseFinish()
		}
		result <- err
	}()
	var late *host.HostResponse
	select {
	case late = <-replyReady:
	case <-ctx.Done():
		t.Fatal("the executor did not produce its reply")
	}
	nonce := prepared.Nonce()
	require.NotEmpty(t, user.MarshalFinishTx(late.Mempool, nonce))
	require.Len(t, late.StateHash, 32)
	require.Equal(t, nonce, late.Nonce)
	// Trim the gateway's retained prefix while the executor's reply is in flight.
	// Hide the Finish from catch-up replies so only the delayed reply can supply it.
	executor := nodes[prepared.HostIdx()]
	executor.HostMempool().RemoveIncluded(late.Mempool)
	_, err = session.PrepareInference(ctx, params)
	require.NoError(t, err)
	require.NoError(t, session.CatchUpAllHosts(ctx))
	for _, diff := range session.Diffs() {
		require.Greater(t, diff.Nonce, late.Nonce)
	}
	stored, err := db.GetDiffs(escrowID, nonce, nonce)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Equal(t, late.StateHash, stored[0].PostStateRoot)
	record, ok := machine.Inference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, record.Status)

	close(releaseReply)
	select {
	case err = <-result:
	case <-ctx.Done():
		t.Fatal("the gateway did not process the delayed reply")
	}
	want := types.StatusFinished
	if change != nil {
		want = types.StatusStarted
	}
	if wantErr != nil {
		require.ErrorIs(t, err, wantErr)
	} else {
		require.NoError(t, err)
	}
	require.NoError(t, session.DrainUnpinnedPending(ctx))
	record, ok = machine.Inference(nonce)
	require.True(t, ok)
	require.Equal(t, want, record.Status)
}
