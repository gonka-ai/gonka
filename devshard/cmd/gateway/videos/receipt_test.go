package videos

import (
	"context"
	"io"
	"testing"
	"time"

	"devshard/cmd/gateway/internal/leakcheck"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/store"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/user"
)

func TestMain(m *testing.M) {
	leakcheck.VerifyTestMain(m)
}

const (
	receiptHosts   = 3
	receiptDeposit = 1_000_000
)

type answeringHost struct{ answer *host.HostResponse }

func (h answeringHost) Send(_ context.Context, _ host.HostRequest, _ io.Writer, onReceipt func(*host.HostResponse)) (*host.HostResponse, error) {
	onReceipt(h.answer)
	return nil, errUnreachable
}

type realSession struct {
	registry.EscrowSession
	session *user.Session
}

func (s realSession) UserSession() *user.Session { return s.session }

// Test flow:
//  1. Send a nonce through a real session to hosts whose receipt is missing, signed by someone else, without its time, and valid; every host then drops the connection.
//  2. Assert the nonce counts as taken for the valid receipt alone: with any other the escrow still holds it as unanswered, and only a refusal vote gets its price back.
func TestOnlyAValidReceiptTakesTheNonce(t *testing.T) {
	confirmedAt := time.Now().Unix()
	for _, testCase := range []struct {
		name    string
		want    bool
		receipt func(executor, stranger *signing.Secp256k1Signer, sign func(*signing.Secp256k1Signer) []byte) *host.HostResponse
	}{
		{"none", false, func(_, _ *signing.Secp256k1Signer, _ func(*signing.Secp256k1Signer) []byte) *host.HostResponse {
			return &host.HostResponse{}
		}},
		{"a stranger's", false, func(_, stranger *signing.Secp256k1Signer, sign func(*signing.Secp256k1Signer) []byte) *host.HostResponse {
			return &host.HostResponse{Receipt: sign(stranger), ConfirmedAt: confirmedAt}
		}},
		{"without its time", false, func(executor, _ *signing.Secp256k1Signer, sign func(*signing.Secp256k1Signer) []byte) *host.HostResponse {
			return &host.HostResponse{Receipt: sign(executor)}
		}},
		{"valid", true, func(executor, _ *signing.Secp256k1Signer, sign func(*signing.Secp256k1Signer) []byte) *host.HostResponse {
			return &host.HostResponse{Receipt: sign(executor), ConfirmedAt: confirmedAt}
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			signers := make([]*signing.Secp256k1Signer, receiptHosts)
			hosts := make([]*answeringHost, receiptHosts)
			clients := make([]user.HostClient, receiptHosts)
			for index := range signers {
				signers[index], hosts[index] = testutil.MustGenerateKey(t), &answeringHost{}
				clients[index] = hosts[index]
			}
			group := testutil.MakeGroup(signers)
			creator, verifier := testutil.MustGenerateKey(t), signing.NewSecp256k1Verifier()
			machine := statetest.MustStateMachine(t, videoEscrow, testutil.DefaultConfig(len(group)), group, receiptDeposit, creator.Address(), verifier)
			session, err := user.NewSession(machine, creator, videoEscrow, group, clients, verifier)
			if err != nil {
				t.Fatalf("NewSession() = %v", err)
			}
			defer func() { _ = session.Close() }()
			prepared, err := session.PrepareInferenceFn(func(user.HostBinding) (user.InferenceParams, bool, context.Context, error) {
				return user.InferenceParams{Model: videoModel, Prompt: testutil.TestPrompt, InputLength: uint64(len(testutil.TestPrompt)), MaxTokens: testutil.TestMaxTokens, StartedAt: confirmedAt}, false, nil, nil
			})
			if err != nil {
				t.Fatalf("PrepareInferenceFn() = %v", err)
			}
			record, _ := machine.GetInference(prepared.Nonce())
			sign := func(signer *signing.Secp256k1Signer) []byte {
				return testutil.SignExecutorReceipt(t, signer, videoEscrow, prepared.Nonce(), record.PromptHash, record.Model, record.InputLength, record.MaxTokens, record.StartedAt, confirmedAt)
			}
			hosts[prepared.HostIdx()].answer = testCase.receipt(signers[prepared.HostIdx()], creator, sign)

			sent := sentVideo{video: store.VideoRecord{Nonce: prepared.Nonce(), CreatedAt: time.Unix(confirmedAt, 0)}, prepared: prepared, session: realSession{session: session}}
			if isTaken, _ := dispatch(t.Context(), sent, io.Discard, func() {}); isTaken != testCase.want {
				t.Errorf("taken = %t, want %t", isTaken, testCase.want)
			}
		})
	}
}
