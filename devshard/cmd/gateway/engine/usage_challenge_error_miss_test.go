package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/scheduler"
	"devshard/gatewayprotocol/streamevidence"
	"devshard/gatewayprotocol/usagechallenge"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/transport"
	"devshard/types"
	"devshard/user"
)

const usageErrorStream = "data: {\"error\":{\"message\":\"EngineCore encountered an issue\",\"type\":\"InternalServerError\"}}\n\ndata: [DONE]\n\n"

type errorStreamHostClient struct {
	user.InProcessClient
	server *transport.Server
}

func (c *errorStreamHostClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receipt func(*host.HostResponse)) (*host.HostResponse, error) {
	reply, err := c.InProcessClient.Send(ctx, req, nil, receipt)
	if err == nil && stream != nil {
		_, err = io.WriteString(stream, usageErrorStream)
	}
	return reply, err
}

func (c *errorStreamHostClient) VerifyTimeout(context.Context, uint64, types.TimeoutReason, *host.InferencePayload, []types.Diff, host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, 0, nil, "", errors.New("test expects an error-miss vote")
}

func (c *errorStreamHostClient) VerifyErrorMiss(ctx context.Context, id uint64, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	req := transport.VerifyErrorMissRequest{InferenceID: id, FinishTx: artifacts.FinishTx, ResponsePayload: artifacts.ResponsePayload}
	for _, diff := range diffs {
		wire, err := transport.DiffToJSON(diff)
		if err != nil {
			return false, nil, 0, nil, "", err
		}
		req.Diffs = append(req.Diffs, wire)
	}
	response, err := c.server.ServeVerifyErrorMiss(ctx, req)
	if err != nil {
		return false, nil, 0, nil, "", err
	}
	txs, err := transport.DevshardTxsFromBytes(response.Mempool)
	return response.Accept, response.Signature, response.VoterSlot, txs, response.RejectCause, err
}

type errorMissDispatch struct {
	*user.Session
	applyFinishFirst bool
	boundHash        [32]byte
}

func (d errorMissDispatch) CatchUp(ctx context.Context, nonce scheduler.Prepared, _ func()) error {
	return d.CatchUpBeforeSend(ctx, nonce.(*user.PreparedInference))
}

func (d errorMissDispatch) Send(ctx context.Context, nonce scheduler.Prepared, stream io.Writer, receipt func()) (Response, error) {
	prepared := nonce.(*user.PreparedInference)
	reply, err := d.SendOnly(ctx, prepared, stream, receipt)
	if err != nil {
		return nil, err
	}
	id := prepared.Nonce()
	if !d.applyFinishFirst {
		d.PinPendingFinish(id)
	}
	if err := d.ProcessResponse(prepared.HostIdx(), reply, id); err != nil {
		return nil, err
	}
	if d.applyFinishFirst {
		if err := d.SendPendingDiff(ctx); err != nil {
			return nil, err
		}
	}
	return errorMissReply{
		fakeResponse: fakeResponse{confirmed: true, confirmedAt: reply.ConfirmedAt, finishTx: user.MarshalFinishTx(reply.Mempool, id)},
		dispatch:     d, id: id,
	}, nil
}

type errorMissReply struct {
	fakeResponse
	dispatch errorMissDispatch
	id       uint64
}

func (r errorMissReply) ReleaseFinish() {
	if !r.dispatch.applyFinishFirst {
		r.dispatch.UnpinPendingFinish(r.id)
	}
}

func (r errorMissReply) BindServedStream(facts ServedStreamFacts, decision user.UsageChallengeDecision) {
	facts.Hashes = [][32]byte{r.dispatch.boundHash}
	r.dispatch.BindServedStream(r.id, facts.ServedStreamFacts, decision)
}

type errorMissChallengeSink struct {
	usagechallenge.Builder
	reports []user.UsageChallengeEvent
}

func (*errorMissChallengeSink) Open(string)                                                   {}
func (*errorMissChallengeSink) FloorMoved(string, int64)                                      {}
func (*errorMissChallengeSink) Handoff(string, uint64, int64, []types.SlotAssignment, uint32) {}
func (*errorMissChallengeSink) Cancel(string, uint64, types.TimeoutReason)                    {}
func (*errorMissChallengeSink) Close(string)                                                  {}
func (*errorMissChallengeSink) HoldUsageChallenge(string) (func(), bool)                      { return func() {}, true }
func (*errorMissChallengeSink) RegisterUsageChallenge(string, uint64, types.UsageChallengeReason, int64, func()) bool {
	return false
}
func (*errorMissChallengeSink) CancelUsageChallenge(string, uint64, string) {}
func (s *errorMissChallengeSink) ReportUsageChallenge(event user.UsageChallengeEvent) {
	s.reports = append(s.reports, event)
}

// Test flow:
//  1. Deliver a provable error and its Finish in both orders.
//  2. Verify the error miss proof prevents a usage dispute.
func TestErrorMissProofPrecludesUsageChallengeInEitherFinishOrder(t *testing.T) {
	t.Run("stream before applied Finish", func(t *testing.T) { synctest.Test(t, func(t *testing.T) { runErrorMissWithFinishOrder(t, false) }) })
	t.Run("applied Finish before stream binding", func(t *testing.T) { synctest.Test(t, func(t *testing.T) { runErrorMissWithFinishOrder(t, true) }) })
}

func runErrorMissWithFinishOrder(t *testing.T, finishFirst bool) {
	t.Helper()
	const escrowID, balance = "error-miss-opening", 1 << 20
	ctx := t.Context()
	creator := testutil.MustGenerateKey(t)
	signers := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	group := testutil.MakeGroup(signers)
	cfg := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	oracle := host.StaticTipOracle(100)
	header, err := oracle.Latest(ctx)
	require.NoError(t, err)
	times := headertime.New()
	times.Observe(header, headertime.OriginChain, true)
	newMachine := func() *state.StateMachine {
		return statetest.MustStateMachine(t, escrowID, cfg, group, balance, creator.Address(), verifier,
			state.WithVersion("v7"), state.WithHeaderTimes(times))
	}
	answer := stub.NewInferenceEngine()
	answer.InputTokens, answer.OutputTokens = 6, 1
	answer.ResponseBody, err = streamevidence.Payload(streamevidence.DataLines([]byte(usageErrorStream)))
	require.NoError(t, err)
	boundHash := sha256.Sum256(answer.ResponseBody)
	answer.ResponseHash = boundHash[:]
	answer.ServedHash, err = stub.HashServedView(answer.ResponseBody)
	require.NoError(t, err)
	clients := make([]user.HostClient, len(group))
	for i, signer := range signers {
		node, err := host.NewHost(newMachine(), signer, answer, escrowID, group, nil, host.WithGrace(100), host.WithChainOracle(oracle))
		require.NoError(t, err)
		t.Cleanup(node.Close)
		server, err := transport.NewServer(node, nil, verifier, creator.Address())
		require.NoError(t, err)
		clients[i] = &errorStreamHostClient{InProcessClient: user.InProcessClient{Host: node}, server: server}
	}
	machine := newMachine()
	sink := &errorMissChallengeSink{}
	session, err := user.NewSession(machine, creator, escrowID, group, clients, verifier,
		user.WithDisableHeightSyncHeartbeat(true), user.WithTimeoutSink(sink), user.WithQuietSettleDelay(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	require.NoError(t, session.DriveTimeoutFloor(ctx))
	prepared, err := session.PrepareInference(ctx, user.InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt, MaxTokens: testutil.TestMaxTokens,
		InputLength: uint64(len(testutil.TestPrompt)), StartedAt: time.Now().Unix(), Stream: true,
	})
	require.NoError(t, err)

	events := make(chan AttemptEvent, 16)
	runAttempt(ctx, AttemptSpec{
		Nonce: prepared, Dispatch: errorMissDispatch{Session: session, applyFinishFirst: finishFirst, boundHash: boundHash},
		ReleaseSlot: func() {}, Classifier: newTestClassifier(false, nil), Sink: io.Discard, Events: events, Now: time.Now,
	})
	close(events)
	var records []AttemptEvent
	for event := range events {
		records = append(records, event)
	}
	attempt := doneEvent(t, records).Outcome
	defer attempt.MissProof.releaseHeldFinish()
	require.Equal(t, finishFirst, session.IsNonceCanonicalFinished(prepared.Nonce()))
	steps := (RaceOutcome{Attempts: []AttemptOutcome{*attempt}}).TimeoutPlan()
	require.Len(t, steps, 1)
	require.Equal(t, SettleByMissClaim, steps[0].Kind)
	_, err = NewSessionTimeouts(session, nil).SettleTimeout(ctx, steps[0])
	require.ErrorIs(t, err, user.ErrInferenceMissed)

	snapshot := machine.SnapshotState()
	require.Equal(t, types.StatusTimedOut, snapshot.Inferences[prepared.Nonce()].Status)
	require.Equal(t, uint32(1), snapshot.HostStats[uint32(prepared.HostIdx())].Missed)
	require.EqualValues(t, balance, machine.Balance())
	for _, diff := range session.Diffs() {
		for _, tx := range diff.Txs {
			require.Nil(t, tx.GetUsageChallenge())
		}
	}
	for _, report := range sink.reports {
		require.NotEqual(t, user.UsageChallengeTriggered, report.Stage)
	}
}
