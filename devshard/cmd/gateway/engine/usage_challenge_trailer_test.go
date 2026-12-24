package engine

import (
	"context"
	"crypto/sha256"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"common/completionapi"
	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/scheduler"
	"devshard/gatewayprotocol/streamevidence"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/transport"
	"devshard/user"
)

type interruptedTrailerDispatch struct{ errorMissDispatch }

func (d interruptedTrailerDispatch) Send(ctx context.Context, nonce scheduler.Prepared, stream io.Writer, receipt func()) (Response, error) {
	reply, err := d.errorMissDispatch.Send(ctx, nonce, stream, receipt)
	if err != nil {
		return reply, err
	}
	return reply, transport.ErrSSEStreamTruncated
}

// Test flow:
//  1. Deliver a receipt, a complete executor error and the stream terminator from an in-process host.
//  2. Interrupt the metadata trailer and commit the matching signed Finish before or after binding.
//  3. Require a successful miss settlement or a CPU trigger for the paid error.
func TestAnInterruptedTrailerPreservesTheExecutorErrorClaim(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name        string
		finishFirst bool
	}{
		{"stream first", false},
		{"Finish first", true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkInterruptedTrailer(t, testCase.finishFirst)
			})
		})
	}
}

func checkInterruptedTrailer(t *testing.T, finishFirst bool) {
	t.Helper()
	const (
		escrowID     = "interrupted-trailer"
		balance      = 1 << 20
		height       = 100
		grace        = 100
		inputTokens  = 6
		outputTokens = 1
	)
	ctx := t.Context()
	creator := testutil.MustGenerateKey(t)
	signers := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	group := testutil.MakeGroup(signers)
	configuration := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	oracle := host.StaticTipOracle(height)
	header, err := oracle.Latest(ctx)
	require.NoError(t, err)
	times := headertime.New()
	times.Observe(header, headertime.OriginChain, true)
	newMachine := func() *state.StateMachine {
		return statetest.MustStateMachine(t, escrowID, configuration, group, balance, creator.Address(), verifier,
			state.WithStateRootAndProtocolVersion("v7"), state.WithHeaderTimes(times))
	}
	answer := stub.NewInferenceEngine()
	answer.InputTokens, answer.OutputTokens = inputTokens, outputTokens
	answer.ResponseBody, err = streamevidence.Payload(streamevidence.DataLines([]byte(usageErrorStream)))
	require.NoError(t, err)
	require.True(t, streamevidence.ProvesErrorMiss(answer.ResponseBody))
	boundHash := sha256.Sum256(answer.ResponseBody)
	answer.ResponseHash = boundHash[:]
	answer.ServedHash, err = stub.HashServedView(answer.ResponseBody)
	require.NoError(t, err)
	received := completionapi.NewReceivedResponseHasher()
	for line := range strings.SplitSeq(usageErrorStream, "\n") {
		received.Add(line)
	}
	require.Contains(t, received.Sums(), boundHash)
	clients := make([]user.HostClient, len(group))
	for index, signer := range signers {
		node, err := host.NewHost(newMachine(), signer, answer, escrowID, group, nil, host.WithGrace(grace), host.WithChainOracle(oracle))
		require.NoError(t, err)
		t.Cleanup(node.Close)
		server, err := transport.NewServer(node, nil, verifier, creator.Address())
		require.NoError(t, err)
		clients[index] = &errorStreamHostClient{InProcessClient: user.InProcessClient{Host: node}, server: server}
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
	dispatch := errorMissDispatch{Session: session, applyFinishFirst: finishFirst, boundHash: boundHash}
	fixture := newAttemptFixture(&fakeDispatcher{}, &fakeClassifier{})
	fixture.spec.Nonce = prepared
	fixture.spec.Dispatch = interruptedTrailerDispatch{dispatch}
	fixture.spec.Classifier = newTestClassifier(false, nil)
	fixture.spec.Now = time.Now
	runAttempt(ctx, fixture.spec)
	outcome := doneEvent(t, fixture.drain()).Outcome
	defer outcome.MissProof.releaseHeldFinish()
	require.Equal(t, TerminalStreamTruncated, outcome.Terminal)
	require.False(t, outcome.ReceiptTime.IsZero())
	require.Equal(t, finishFirst, session.IsNonceCanonicalFinished(prepared.Nonce()))
	if outcome.claimsMiss() {
		steps := (RaceOutcome{Attempts: []AttemptOutcome{*outcome}}).TimeoutPlan()
		require.Len(t, steps, 1)
		require.Equal(t, SettleByMissClaim, steps[0].Kind)
		_, err = NewSessionTimeouts(session, nil).SettleTimeout(ctx, steps[0])
		require.ErrorIs(t, err, user.ErrInferenceMissed)
		require.EqualValues(t, balance, machine.Balance())
		return
	}
	if !finishFirst {
		require.NoError(t, session.SendPendingDiff(ctx))
	}
	record, live := machine.Inference(prepared.Nonce())
	require.True(t, live)
	require.Positive(t, record.ActualCost)
	require.Equal(t, answer.ResponseHash, record.ResponseHash)
	var triggered bool
	for _, report := range sink.reports {
		triggered = triggered || report.Stage == user.UsageChallengeTriggered && report.Nonce == prepared.Nonce()
	}
	require.True(t, triggered, "no miss claim and no CPU trigger for a paid, proven error")
}
