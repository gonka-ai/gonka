package videos

import (
	"bytes"
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/store"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
	"devshard/user"
)

const (
	receiptBlock  = 100
	followUpBlock = 140
)

// filmingHost gives its receipt and streams nothing until the gateway hangs up; a repeated nonce gets the made video and the Finish signed for the first one.
type filmingHost struct {
	receipt *host.HostResponse
	finish  *types.DevshardTx
	orders  int
}

func (h *filmingHost) Send(ctx context.Context, request host.HostRequest, answer io.Writer, onReceipt func(*host.HostResponse)) (*host.HostResponse, error) {
	if request.Payload == nil {
		return &host.HostResponse{}, nil
	}
	h.orders++
	if h.orders == 1 {
		onReceipt(h.receipt)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if _, err := io.WriteString(answer, completedRecord); err != nil {
		return nil, err
	}
	return &host.HostResponse{HasEnvelope: true, EnvelopeHeight: followUpBlock, Mempool: []*types.DevshardTx{h.finish}}, nil
}

type liveSession struct {
	fakeSession
	session *user.Session
}

func (s liveSession) UserSession() *user.Session { return s.session }

func (s liveSession) ArmQuietSettle() { s.session.ArmQuietSettle() }

type liveWorld struct {
	*world
	session  liveSession
	prepared *user.PreparedInference
}

func (w liveWorld) Pick(ctx context.Context, request scheduler.RequestProfile) (scheduler.Assignment, error) {
	assignment, err := w.world.Pick(ctx, request)
	assignment.Nonce = w.prepared
	return assignment, err
}

func (w liveWorld) AcquireCommitted(escrowID string) (registry.EscrowSession, func(), bool) {
	_, release, isHeld := w.world.AcquireCommitted(escrowID)
	return w.session, release, isHeld
}

// Test flow:
//  1. Order the first video of a fresh escrow over a real session; the host gives a receipt at block 100 and streams nothing, so the gateway hangs up.
//  2. Have the host report the video completed; the same nonce sent again brings the Finish of block 100 on a reply of block 140.
//  3. Send the escrow nothing more until its quiet settle has run; assert the nonce is Finished in the state for the tokens the host metered, after two sends and no vote.
func TestTheFirstVideoOfAnEscrowIsPaidByItsFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inputTokens, outputTokens = 10, 20
		blockHash := bytes.Repeat([]byte{0xaa}, 32)
		signers := make([]*signing.Secp256k1Signer, receiptHosts)
		hosts := make([]*filmingHost, receiptHosts)
		clients := make([]user.HostClient, receiptHosts)
		for index := range signers {
			signers[index], hosts[index] = testutil.MustGenerateKey(t), &filmingHost{}
			clients[index] = hosts[index]
		}
		group := testutil.MakeGroup(signers)
		creator, verifier := testutil.MustGenerateKey(t), signing.NewSecp256k1Verifier()
		machine := statetest.MustStateMachine(t, videoEscrow, testutil.DefaultConfig(len(group)), group, receiptDeposit, creator.Address(), verifier)
		session, err := user.NewSession(machine, creator, videoEscrow, group, clients, verifier)
		if err != nil {
			t.Fatalf("NewSession() = %v", err)
		}
		t.Cleanup(func() { _ = session.Close() })
		orderedAt := time.Now().Unix()
		prepared, err := session.PrepareInferenceFn(func(user.HostBinding) (user.InferenceParams, bool, context.Context, error) {
			return user.InferenceParams{Model: videoModel, Prompt: testutil.TestPrompt, InputLength: uint64(len(testutil.TestPrompt)), MaxTokens: testutil.TestMaxTokens, StartedAt: orderedAt}, false, nil, nil
		})
		if err != nil {
			t.Fatalf("PrepareInferenceFn() = %v", err)
		}
		record, _ := machine.GetInference(prepared.Nonce())
		filming, signer := hosts[prepared.HostIdx()], signers[prepared.HostIdx()]
		filming.receipt = &host.HostResponse{
			Receipt: testutil.SignExecutorReceipt(t, signer, videoEscrow, prepared.Nonce(), record.PromptHash, record.Model, record.InputLength, record.MaxTokens, record.StartedAt, orderedAt,
				testutil.ReceiptStamp{Height: receiptBlock, Hash: blockHash}),
			ConfirmedAt: orderedAt, ObservedHeight: receiptBlock, ObservedBlockHash: blockHash, HasEnvelope: true, EnvelopeHeight: receiptBlock,
		}
		finish := &types.MsgFinishInference{
			InferenceId: prepared.Nonce(), EscrowId: videoEscrow, ExecutorSlot: record.ExecutorSlot, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
			InputTokens: inputTokens, OutputTokens: outputTokens, ObservedHeight: receiptBlock, ObservedBlockHash: blockHash,
		}
		finish.ProposerSig = testutil.SignProposerTx(t, signer, finish)
		filming.finish = &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}}

		around := newWorld("host-a")
		live := liveWorld{world: around, session: liveSession{fakeSession{hosts: around.hosts, world: around}, session}, prepared: prepared}
		service := New(Deps{Picker: live, Escrows: live, Records: around, Hosts: around, Voter: around, Events: around, Now: time.Now})
		t.Cleanup(service.Stop)
		if _, err := service.Create(t.Context(), order("video-1")); err != nil {
			t.Fatalf("Create() = %v", err)
		}
		time.Sleep(afterReceipt)
		synctest.Wait()
		around.hostSays(HostState{Status: store.VideoCompleted, Progress: 100}, nil)
		passPolls(1)
		if video := around.of("video-1"); video.Status != store.VideoCompleted {
			t.Fatalf("video = %+v, want it completed", video)
		}
		time.Sleep(user.DefaultQuietSettleDelay)
		synctest.Wait()

		settled, _ := machine.GetInference(prepared.Nonce())
		wantCost := (inputTokens + outputTokens) * testutil.DefaultConfig(len(group)).TokenPrice
		if settled.Status != types.StatusFinished || settled.ActualCost != wantCost || wantCost >= record.ReservedCost {
			t.Errorf("the nonce is %v at cost %d of %d reserved, want it finished at cost %d", settled.Status, settled.ActualCost, record.ReservedCost, wantCost)
		}
		if filming.orders != 2 || len(around.votes) != 0 {
			t.Errorf("sends = %d, votes = %v, want two sends of one nonce and no vote", filming.orders, around.votes)
		}
	})
}
