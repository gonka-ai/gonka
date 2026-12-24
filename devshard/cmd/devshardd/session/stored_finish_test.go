package session

import (
	"context"
	"crypto/sha256"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"common/chain"
	"common/httpguard"
	"common/storage/payloads"

	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/cmd/devshardd/inference"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/stub"
	"devshard/transport"
	"devshard/types"
)

const (
	lostFinishEscrow    = "9731"
	lostFinishEpoch     = uint64(7)
	lostFinishInference = uint64(1)
	lostFinishExecutor  = 1
	lostFinishVoter     = 2
	lostFinishWait      = 5 * time.Second
)

// Test flow:
//  1. Apply a started inference on its executor and store the response, but let no one sequence its finish.
//  2. Open a second executor process over the same session and payload storage. It has no ML node and gets no prompt.
//  3. Ask another host for its vote on the execution timeout, which challenges the executor over the network.
//  4. Assert the vote is a rejection that carries the finish of the stored bytes, and the finish closes the inference without a miss.
func TestAnExecutorRestartedBeforeItsFinishWasSequencedGetsNoMiss(t *testing.T) {
	httpguard.SetAllowPrivate(true)
	t.Cleanup(func() { httpguard.SetAllowPrivate(false) })

	for name, testCase := range map[string]struct {
		prompt       string
		response     string
		inputTokens  uint64
		outputTokens uint64
	}{
		"chat": {
			prompt:      `{"max_tokens":64,"messages":[{"content":"hi","role":"user"}],"model":"llama"}`,
			response:    `{"id":"1","object":"chat.completion","model":"llama","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
			inputTokens: 7, outputTokens: 3,
		},
		"video": {
			prompt:       `{"fps":24,"height":720,"max_tokens":108000,"model":"llama","prompt":"a cat","seconds":5,"width":1280}`,
			response:     `{"id":"1","object":"video","model":"llama","status":"completed","bytes":5,"usage":{"prompt_tokens":0,"completion_tokens":108000,"total_tokens":108000}}`,
			outputTokens: 108_000,
		},
		"failed video": {
			prompt:   `{"fps":24,"height":720,"max_tokens":108000,"model":"llama","prompt":"a cat","seconds":5,"width":1280}`,
			response: `{"id":"1","object":"video","model":"llama","status":"failed","error":{"message":"no place","code":429}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			hosts, escrow := lostFinishGroup(t)
			start, confirm := startedDiffs(t, hosts, testCase.prompt)
			stored := payloads.NewFileStorage(t.TempDir())
			sessions := newManagerTestStore(t)
			openExecutor := func() *HostManager {
				engine := inference.NewEngine(nil, nil, nil, stored, nil, new(chain.Phase), false, nil)
				return waitRecoveryRepairsOnCleanup(t, NewHostManager(
					sessions, hosts.executor(), engine, stub.NewValidationEngine(),
					nil, testutil.RuntimeTestVersion, &mockBridge{escrow: escrow}, stored, nil,
				))
			}
			first := openExecutor()
			applyDiffs(t, first, hosts.user, start, confirm)
			require.NoError(t, stored.Store(context.Background(), lostFinishEscrow, lostFinishInference, lostFinishEpoch, []byte(testCase.prompt), []byte(testCase.response)))
			first.CloseHosts()

			restarted := echo.New()
			openExecutor().Register(restarted.Group(devshardpkg.DefaultRoutePrefix()))
			server := httptest.NewServer(restarted)
			t.Cleanup(server.Close)
			voter := waitRecoveryRepairsOnCleanup(t, NewHostManager(
				newManagerTestStore(t), hosts.signers[lostFinishVoter], stub.NewInferenceEngine(), stub.NewValidationEngine(),
				nil, testutil.RuntimeTestVersion, &mockBridge{
					escrow:   escrow,
					hostURLs: map[string]string{hosts.executor().Address(): server.URL},
				}, nil, nil,
			))
			voting := applyDiffs(t, voter, hosts.user, start, confirm)
			connectExecutor(t, voting, server.URL, hosts)

			vote, err := voting.ServeVerifyTimeout(context.Background(), transport.VerifyTimeoutRequest{
				InferenceID: lostFinishInference,
				Reason:      transport.TimeoutReasonToString(types.TimeoutReason_TIMEOUT_REASON_EXECUTION),
			})

			require.NoError(t, err)
			require.False(t, vote.Accept, "the stored finish must reject the timeout")
			txs, err := transport.DevshardTxsFromBytes(vote.Mempool)
			require.NoError(t, err)
			require.Len(t, txs, 1)
			finish := txs[0].GetFinishInference()
			require.NotNil(t, finish)
			responseHash := sha256.Sum256([]byte(testCase.response))
			require.Equal(t, responseHash[:], finish.ResponseHash)
			require.Equal(t, testCase.inputTokens, finish.InputTokens)
			require.Equal(t, testCase.outputTokens, finish.OutputTokens)

			applyDiffs(t, voter, hosts.user, testutil.SignDiff(t, hosts.user, lostFinishEscrow, 3, txs))
			settled := voting.Host().SnapshotState()
			require.Equal(t, types.StatusFinished, settled.Inferences[lostFinishInference].Status)
			require.Zero(t, settled.HostStats[lostFinishExecutor].Missed)
		})
	}
}

type lostFinishSigners struct {
	signers []*signing.Secp256k1Signer
	user    *signing.Secp256k1Signer
}

func (s lostFinishSigners) executor() *signing.Secp256k1Signer { return s.signers[lostFinishExecutor] }

func lostFinishGroup(t *testing.T) (lostFinishSigners, *bridge.EscrowInfo) {
	t.Helper()
	group := lostFinishSigners{user: mustGenerateKey(t)}
	var addresses []string
	for range 3 {
		signer := mustGenerateKey(t)
		group.signers = append(group.signers, signer)
		addresses = append(addresses, signer.Address())
	}
	return group, &bridge.EscrowInfo{
		EscrowID: lostFinishEscrow, EpochID: lostFinishEpoch, Amount: 1_000_000,
		CreatorAddress: group.user.Address(), Slots: addresses, TokenPrice: 1, ExecutionTimeout: 1,
	}
}

func startedDiffs(t *testing.T, hosts lostFinishSigners, prompt string) (start, confirm types.Diff) {
	t.Helper()
	startTx := testutil.StartTxVersioned(lostFinishInference, testutil.RuntimeTestVersion)
	message := startTx.GetStartInference()
	promptHash := sha256.Sum256([]byte(prompt))
	message.PromptHash, message.InputLength, message.MaxTokens = promptHash[:], uint64(len(prompt)), 108_000
	confirmedAt := message.StartedAt
	receipt := testutil.SignExecutorReceipt(t, hosts.executor(), lostFinishEscrow, lostFinishInference,
		message.PromptHash, message.Model, message.InputLength, message.MaxTokens, message.StartedAt, confirmedAt)
	start = testutil.SignDiff(t, hosts.user, lostFinishEscrow, 1, []*types.DevshardTx{startTx})
	confirm = testutil.SignDiff(t, hosts.user, lostFinishEscrow, 2, []*types.DevshardTx{
		{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: lostFinishInference, ExecutorSig: receipt, ConfirmedAt: confirmedAt,
		}}},
	})
	return start, confirm
}

func applyDiffs(t *testing.T, manager *HostManager, user *signing.Secp256k1Signer, diffs ...types.Diff) *transport.Server {
	t.Helper()
	server, err := manager.sessionForOwner(lostFinishEscrow, user.Address())
	require.NoError(t, err)
	_, err = server.Host().HandleRequest(context.Background(), host.HostRequest{Diffs: diffs})
	require.NoError(t, err)
	return server
}

func connectExecutor(t *testing.T, voting *transport.Server, url string, hosts lostFinishSigners) {
	t.Helper()
	config := transport.DefaultClientConfig()
	config.RoutePrefix = devshardpkg.DefaultRoutePrefix()
	client := transport.NewHTTPClient(url, lostFinishEscrow, hosts.signers[lostFinishVoter], config)
	rpc, ok := transport.SelectTransport(client, hosts.executor().Address(), transport.AllRPCEndpoints(), nil).(*transport.RPCClient)
	require.True(t, ok)
	t.Cleanup(rpc.Close)
	for _, replaced := range voting.PeerClients() {
		replaced.Close()
	}
	voting.SetPeerClients(map[int]transport.HostPeerClient{lostFinishExecutor: rpc})
	ready, cancel := context.WithTimeout(context.Background(), lostFinishWait)
	defer cancel()
	require.NoError(t, rpc.WaitReady(ready))
}
