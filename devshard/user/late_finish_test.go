package user

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/logging"
	"devshard/signing"
	"devshard/stub"
	"devshard/types"
)

const (
	receiptBlock    = 100
	replyBlock      = 140
	unbackedWarning = "omitted host-signed raise: stamp is not backed by a reported envelope"
)

var observedBlockHash = bytes.Repeat([]byte{0xaa}, 32)

func stampedReceipt(t *testing.T, signer signing.Signer, nonce uint64, rec *types.InferenceRecord) *host.HostResponse {
	t.Helper()
	const confirmedAt = 1
	return &host.HostResponse{
		Receipt: testutil.SignExecutorReceipt(t, signer, "escrow-1", nonce, rec.PromptHash, rec.Model, rec.InputLength,
			rec.MaxTokens, rec.StartedAt, confirmedAt, testutil.ReceiptStamp{Height: receiptBlock, Hash: observedBlockHash}),
		ConfirmedAt: confirmedAt, ObservedHeight: receiptBlock, ObservedBlockHash: observedBlockHash,
	}
}

func stampedFinish(t *testing.T, signer signing.Signer, nonce uint64, slot uint32, height uint64) *types.DevshardTx {
	t.Helper()
	tx := meteredFinishTx(t, signer, nonce, slot, "escrow-1")
	finish := tx.GetFinishInference()
	finish.ObservedHeight, finish.ObservedBlockHash, finish.ProposerSig = height, observedBlockHash, nil
	finish.ProposerSig = testutil.SignProposerTx(t, signer, finish)
	return tx
}

func replyAt(envelope uint64, mempool ...*types.DevshardTx) *host.HostResponse {
	return &host.HostResponse{HasEnvelope: true, EnvelopeHeight: envelope, Mempool: mempool}
}

type warningLog struct{ infoLog }

func (l *warningLog) Info(string, ...any) {}

func (l *warningLog) Warn(msg string, fields ...any) { l.infoLog.Info(msg, fields...) }

// Test flow:
//  1. Deliver the executor's receipt, stamped at block 100, on a stream that is then cut, and a later reply that carries the executor's Finish.
//  2. Vary what the log and the host's envelopes said before that reply: nothing published, the confirm published one block below the Finish, a run that had no envelope, a newer envelope seen before an older stream ends, and a reply of another host that is behind the executor or ahead of it.
//  3. Publish what is queued and ask for the timeout; assert the record is Finished at the metered cost and no vote was asked.
//  4. Give the escrow's diffs to a fresh host; assert it applies them all, marks nobody and derives the same floor.
func TestALateFinishReachesTheState(t *testing.T) {
	for _, tc := range []struct {
		name            string
		receiptEnvelope uint64
		publishConfirm  bool
		newerEnvelope   uint64
		finishStamp     uint64
		replyEnvelope   uint64
		isGossiped      bool
	}{
		{name: "first nonce of a fresh escrow", receiptEnvelope: receiptBlock, finishStamp: receiptBlock, replyEnvelope: replyBlock},
		{name: "one block above the floor", receiptEnvelope: receiptBlock, publishConfirm: true, finishStamp: receiptBlock + 1, replyEnvelope: replyBlock},
		{name: "run without an envelope", finishStamp: receiptBlock + 20, replyEnvelope: replyBlock},
		{name: "older stream after a newer envelope", receiptEnvelope: receiptBlock, newerEnvelope: replyBlock + 2, finishStamp: replyBlock + 2, replyEnvelope: replyBlock},
		{name: "gossiped by a host a block behind", receiptEnvelope: receiptBlock, finishStamp: receiptBlock, replyEnvelope: receiptBlock - 1, isGossiped: true},
		{name: "gossiped by a host ahead of a run without an envelope", finishStamp: receiptBlock + 20, replyEnvelope: replyBlock, isGossiped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEarlyFinishFixture(t, 3)
			signer := f.signers[f.execIdx]
			receipt := stampedReceipt(t, signer, f.nonce, f.rec)
			receipt.HasEnvelope, receipt.EnvelopeHeight = tc.receiptEnvelope > 0, tc.receiptEnvelope
			f.session.confirmStartOnReceipt(f.execIdx, f.nonce, receipt)
			if tc.publishConfirm {
				require.NoError(t, f.session.SendPendingDiff(context.Background()))
				require.Equal(t, types.StatusStarted, f.record().Status)
			}
			if tc.newerEnvelope > 0 {
				f.session.confirmStartOnReceipt(f.execIdx, f.nonce, replyAt(tc.newerEnvelope))
			}

			finish := stampedFinish(t, signer, f.nonce, f.rec.ExecutorSlot, tc.finishStamp)
			responder := f.execIdx
			if tc.isGossiped {
				responder = (f.execIdx + 1) % len(f.signers)
			}
			require.NoError(t, f.session.ProcessResponse(responder, replyAt(tc.replyEnvelope, finish), f.nonce))
			require.NoError(t, f.session.SendPendingDiff(context.Background()))
			votes := f.voters(nil)
			_, err := f.handleTimeout(t)

			require.NoError(t, err)
			require.Zero(t, votes.Load())
			require.Equal(t, types.StatusFinished, f.record().Status)
			require.Equal(t, uint64(earlyFinishActualCost), f.record().ActualCost)
			require.Zero(t, f.executorStats().Missed)

			machine := statetest.MustStateMachine(t, "escrow-1", testutil.DefaultConfig(len(f.signers)), f.session.group, earlyFinishBalance, f.session.signer.Address(), signing.NewSecp256k1Verifier())
			replica, err := host.NewHost(machine, f.signers[f.execIdx], stub.NewInferenceEngine(), "escrow-1", f.session.group, nil, host.WithGrace(100))
			require.NoError(t, err)
			_, err = replica.HandleRequest(context.Background(), host.HostRequest{Diffs: f.session.Diffs(), Nonce: f.session.Nonce()})
			require.NoError(t, err)
			require.Empty(t, machine.HeightSyncMarks())
			floor, _, _ := machine.HeightSyncFloorAsOf(f.session.Nonce() + 1)
			require.Equal(t, tc.finishStamp, floor)
		})
	}
}

// Test flow:
//  1. Report block 100 on the executor's receipt and block 150 on a reply of a host that has no part in the Finish.
//  2. Deliver a Finish stamped 141 on the executor's reply of block 140.
//  3. Assert it is refused with a warning and, once the confirm is published, the floor is 100.
func TestAFinishAboveWhatItsHostsReportedIsRefused(t *testing.T) {
	f := newEarlyFinishFixture(t, 3)
	signer := f.signers[f.execIdx]
	receipt := stampedReceipt(t, signer, f.nonce, f.rec)
	receipt.HasEnvelope, receipt.EnvelopeHeight = true, receiptBlock
	f.session.confirmStartOnReceipt(f.execIdx, f.nonce, receipt)
	bystander := (f.execIdx + 1) % len(f.signers)
	require.NoError(t, f.session.ProcessResponse(bystander, replyAt(replyBlock+10), f.nonce))
	logs := &warningLog{}
	logging.SetLogger(logs)
	t.Cleanup(func() { logging.SetLogger(slogLog{}) })

	finish := stampedFinish(t, signer, f.nonce, f.rec.ExecutorSlot, replyBlock+1)
	require.NoError(t, f.session.ProcessResponse(f.execIdx, replyAt(replyBlock, finish), f.nonce))

	require.Nil(t, pendingFinishFor(f.session, f.nonce))
	require.True(t, logs.contains(unbackedWarning))
	require.NoError(t, f.session.SendPendingDiff(context.Background()))
	floor, _, _ := f.session.StateMachine().HeightSyncFloorAsOf(f.session.Nonce() + 1)
	require.Equal(t, uint64(receiptBlock), floor)
}
