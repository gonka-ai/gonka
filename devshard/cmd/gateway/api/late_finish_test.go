package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
	"devshard/user"
)

const (
	receiptBlock    = 100
	laterReplyBlock = 140
)

var observedBlockHash = bytes.Repeat([]byte{0xaa}, 32)

// cutOffHost loses the first stream after its receipt and delivers that nonce's Finish on the reply to the next one.
type cutOffHost struct {
	flushingHost
	lateFinish *types.DevshardTx
}

func (h *cutOffHost) Send(_ context.Context, request host.HostRequest, _ io.Writer, onReceipt func(*host.HostResponse)) (*host.HostResponse, error) {
	if request.Payload == nil {
		return &host.HostResponse{}, nil
	}
	if h.lateFinish != nil {
		return &host.HostResponse{HasEnvelope: true, EnvelopeHeight: laterReplyBlock, Mempool: []*types.DevshardTx{h.lateFinish}}, nil
	}
	_, confirmedAt, finish := h.executorProof(request.Nonce)
	record, _ := h.machine.GetInference(request.Nonce)
	executor := h.signers[record.ExecutorSlot]
	finish.ObservedHeight, finish.ObservedBlockHash, finish.ProposerSig = receiptBlock, observedBlockHash, nil
	finish.ProposerSig = testutil.SignProposerTx(h.t, executor, finish)
	h.lateFinish = &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}}
	onReceipt(&host.HostResponse{
		Receipt: testutil.SignExecutorReceipt(h.t, executor, liveEscrowID, request.Nonce, record.PromptHash, record.Model, record.InputLength, record.MaxTokens, record.StartedAt, confirmedAt,
			testutil.ReceiptStamp{Height: receiptBlock, Hash: observedBlockHash}),
		ConfirmedAt: confirmedAt, ObservedHeight: receiptBlock, ObservedBlockHash: observedBlockHash, HasEnvelope: true, EnvelopeHeight: receiptBlock,
	})
	return nil, errHostGone
}

// Test flow:
//  1. Commit three chats on a fresh escrow of two hosts, so the first and the third belong to one host.
//  2. Send the first; its stream is cut after a receipt of block 100. Send the third; its reply of block 140 carries the first one's Finish.
//  3. Release that reply and let the quiet settle run with no more traffic; assert the first nonce is Finished in the state.
func TestAChatsFinishOnALaterReplyReachesTheState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &cutOffHost{}
		session, machine := newLiveSession(t, upstream, upstream)
		first := prepareNonce(t, session)
		prepareNonce(t, session)
		third := prepareNonce(t, session)
		if first.HostIdx() != third.HostIdx() {
			t.Fatalf("hosts = %d and %d, want one", first.HostIdx(), third.HostIdx())
		}
		target := escrowTarget{session: session}

		if _, err := target.Send(t.Context(), first, io.Discard, nil); !errors.Is(err, errHostGone) {
			t.Fatalf("first Send = %v, want %v", err, errHostGone)
		}
		response, err := target.Send(t.Context(), third, io.Discard, nil)
		if err != nil {
			t.Fatalf("later Send = %v, want nil", err)
		}
		response.ReleaseFinish()
		time.Sleep(user.TestQuietSettleDelay)
		synctest.Wait()

		if record, _ := machine.GetInference(first.Nonce()); record.Status != types.StatusFinished {
			t.Errorf("first nonce = %v, want it finished", record.Status)
		}
	})
}
