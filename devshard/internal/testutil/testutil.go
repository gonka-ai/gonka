package testutil

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/signing"
	"devshard/types"
)

// TestMaxTokens is the happy-path reservation used by fixtures.
const TestMaxTokens = 64

var deterministicMarshal = proto.MarshalOptions{Deterministic: true}

// TestPrompt is exactly 100 bytes and embeds TestMaxTokens so host workload
// checks (input_length == len(prompt), body max_tokens <= declared, declared
// >= floor) pass with the StartTx defaults below.
var TestPrompt = mustTestPrompt(TestMaxTokens)
var TestPromptHash = mustCanonicalPromptHash(TestPrompt)

// TestResponseHash and TestServedHash are Finish hashes of the length the state machine requires.
var (
	TestResponseHash = sha256Of("response")
	TestServedHash   = sha256Of("served")
)

func sha256Of(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

func mustTestPrompt(maxTokens uint64) []byte {
	const total = 100
	prefix := `{"model":"llama","messages":[{"role":"user","content":"`
	suffix := fmt.Sprintf(`"}],"max_tokens":%d}`, maxTokens)
	n := total - len(prefix) - len(suffix)
	if n < 1 {
		panic("testutil: TestPrompt cannot stay 100 bytes at this TestMaxTokens")
	}
	return []byte(prefix + strings.Repeat("x", n) + suffix)
}

func mustCanonicalPromptHash(prompt []byte) [32]byte {
	h, err := devshard.CanonicalPromptHash(prompt)
	if err != nil {
		panic(err)
	}
	var arr [32]byte
	copy(arr[:], h)
	return arr
}

func MustGenerateKey(t testing.TB) *signing.Secp256k1Signer {
	t.Helper()
	s, err := signing.GenerateKey()
	require.NoError(t, err)
	return s
}

// MustSignerFromHex creates a signer from a fixed hex private key.
// Use for reproducible tests where the derived seed must be deterministic.
func MustSignerFromHex(t *testing.T, hexKey string) *signing.Secp256k1Signer {
	t.Helper()
	s, err := signing.SignerFromHex(hexKey)
	require.NoError(t, err)
	return s
}

func MakeGroup(signers []*signing.Secp256k1Signer) []types.SlotAssignment {
	group := make([]types.SlotAssignment, len(signers))
	for i, s := range signers {
		group[i] = types.SlotAssignment{
			SlotID:           uint32(i),
			ValidatorAddress: s.Address(),
		}
	}
	return group
}

// TestInferenceSealGraceSeconds is a tiny wall-clock grace for unit tests so
// prune/seal scenarios never wait on the production default (3600s).
const TestInferenceSealGraceSeconds uint32 = 1

// DefaultConfig returns a SessionConfig with VoteThreshold = numHosts/2
// and the production default ValidationRate.
func DefaultConfig(numHosts int) types.SessionConfig {
	return types.NormalizeSessionConfig(types.SessionConfig{
		RefusalTimeout:            60,
		ExecutionTimeout:          1200,
		TokenPrice:                1,
		VoteThreshold:             uint32(numHosts) / 2,
		ValidationRate:            5000,
		CreateDevshardFee:         0,
		FeePerNonce:               0,
		InferenceSealGraceSeconds: TestInferenceSealGraceSeconds,
	}, numHosts)
}

func SignDiff(t *testing.T, signer signing.Signer, escrowID string, nonce uint64, txs []*types.DevshardTx) types.Diff {
	t.Helper()
	return SignDiffWithRoot(t, signer, escrowID, nonce, txs, nil)
}

func SignDiffWithRoot(t *testing.T, signer signing.Signer, escrowID string, nonce uint64, txs []*types.DevshardTx, postStateRoot []byte) types.Diff {
	t.Helper()
	content := &types.DiffContent{Nonce: nonce, Txs: txs, EscrowId: escrowID, PostStateRoot: postStateRoot}
	data, err := deterministicMarshal.Marshal(content)
	require.NoError(t, err)
	sig, err := signer.Sign(data)
	require.NoError(t, err)
	return types.Diff{Nonce: nonce, Txs: txs, UserSig: sig, PostStateRoot: postStateRoot}
}

func SignProposerTx(t *testing.T, signer signing.Signer, msg proto.Message) []byte {
	t.Helper()
	data, err := types.CanonicalSignedBytes(msg)
	require.NoError(t, err)
	sig, err := signer.Sign(data)
	require.NoError(t, err)
	return sig
}

// ReceiptStamp is the optional observed_height pair on ExecutorReceiptContent.
type ReceiptStamp struct {
	Height uint64
	Hash   []byte
}

func SignExecutorReceipt(t *testing.T, signer signing.Signer, escrowID string, inferenceID uint64, promptHash []byte, model string, inputLength, maxTokens uint64, startedAt, confirmedAt int64, stamp ...ReceiptStamp) []byte {
	t.Helper()
	content := &types.ExecutorReceiptContent{
		InferenceId: inferenceID,
		PromptHash:  promptHash,
		Model:       model,
		InputLength: inputLength,
		MaxTokens:   maxTokens,
		StartedAt:   startedAt,
		EscrowId:    escrowID,
		ConfirmedAt: confirmedAt,
	}
	if len(stamp) > 0 && len(stamp[0].Hash) > 0 {
		content.ObservedHeight = stamp[0].Height
		content.ObservedBlockHash = stamp[0].Hash
	}
	data, err := deterministicMarshal.Marshal(content)
	require.NoError(t, err)
	sig, err := signer.Sign(data)
	require.NoError(t, err)
	return sig
}

func SignTimeoutVote(t *testing.T, signer signing.Signer, escrowID string, inferenceID uint64, reason types.TimeoutReason, accept bool) *types.TimeoutVote {
	t.Helper()
	content := &types.TimeoutVoteContent{
		EscrowId:    escrowID,
		InferenceId: inferenceID,
		Reason:      reason,
		Accept:      accept,
	}
	data, err := types.CanonicalSignedBytes(content)
	require.NoError(t, err)
	sig, err := signer.Sign(data)
	require.NoError(t, err)
	return &types.TimeoutVote{
		Accept:    accept,
		Signature: sig,
	}
}

func SignErrorMissVote(t *testing.T, signer signing.Signer, escrowID string, inferenceID uint64, accept bool, responseHash []byte) *types.ErrorMissVote {
	t.Helper()
	content := &types.ErrorMissVoteContent{
		EscrowId:     escrowID,
		InferenceId:  inferenceID,
		Accept:       accept,
		ResponseHash: responseHash,
	}
	data, err := types.CanonicalSignedBytes(content)
	require.NoError(t, err)
	sig, err := signer.Sign(data)
	require.NoError(t, err)
	return &types.ErrorMissVote{
		Accept:    accept,
		Signature: sig,
	}
}

// MakeMultiSlotGroup creates a group where some signers own multiple slots.
// slotsPerSigner[i] is the number of slots assigned to signers[i].
// SlotIDs are assigned sequentially starting from 0.
func MakeMultiSlotGroup(signers []*signing.Secp256k1Signer, slotsPerSigner []int) []types.SlotAssignment {
	var group []types.SlotAssignment
	slotID := uint32(0)
	for i, s := range signers {
		n := 1
		if i < len(slotsPerSigner) {
			n = slotsPerSigner[i]
		}
		for j := 0; j < n; j++ {
			group = append(group, types.SlotAssignment{
				SlotID:           slotID,
				ValidatorAddress: s.Address(),
			})
			slotID++
		}
	}
	return group
}

// SignRevealSeed creates a signed MsgRevealSeed. The seed signature is produced
// by signing the escrowID bytes with the signer's key.
func SignRevealSeed(t *testing.T, signer *signing.Secp256k1Signer, escrowID string, slotID uint32) *types.MsgRevealSeed {
	t.Helper()
	seedSig, err := signer.Sign([]byte(escrowID))
	require.NoError(t, err)
	msg := &types.MsgRevealSeed{
		SlotId:    slotID,
		Signature: seedSig,
		EscrowId:  escrowID,
	}
	data, err := deterministicMarshal.Marshal(msg)
	require.NoError(t, err)
	proposerSig, err := signer.Sign(data)
	require.NoError(t, err)
	msg.ProposerSig = proposerSig
	return msg
}

func StartTx(inferenceID uint64) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
		InferenceId: inferenceID,
		PromptHash:  TestPromptHash[:],
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   TestMaxTokens,
		StartedAt:   1000,
	}}}
}

// StartTxVersioned is StartTx with protocol_version set (gateway start proof).
func StartTxVersioned(inferenceID uint64, version string) *types.DevshardTx {
	tx := StartTx(inferenceID)
	tx.GetStartInference().ProtocolVersion = version
	return tx
}

// FinishDiffs returns the owner's diffs 1 to 3 that start, confirm and finish one inference. It fills in the fields that tie the messages together and signs them.
func FinishDiffs(t *testing.T, user, executor signing.Signer, escrowID string, start *types.MsgStartInference, finish *types.MsgFinishInference) []types.Diff {
	t.Helper()
	confirmedAt := start.StartedAt + 1
	confirm := &types.MsgConfirmStart{
		InferenceId: start.InferenceId, ConfirmedAt: confirmedAt,
		ExecutorSig: SignExecutorReceipt(t, executor, escrowID, start.InferenceId, start.PromptHash, start.Model, start.InputLength, start.MaxTokens, start.StartedAt, confirmedAt),
	}
	finish.InferenceId, finish.EscrowId = start.InferenceId, escrowID
	finish.ProposerSig = SignProposerTx(t, executor, finish)
	return []types.Diff{
		SignDiff(t, user, escrowID, 1, []*types.DevshardTx{{Tx: &types.DevshardTx_StartInference{StartInference: start}}}),
		SignDiff(t, user, escrowID, 2, []*types.DevshardTx{{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: confirm}}}),
		SignDiff(t, user, escrowID, 3, []*types.DevshardTx{{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}}}),
	}
}

// MustGzip compresses body the way a sender puts it on the wire.
func MustGzip(t *testing.T, body []byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, err := writer.Write(body)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return compressed.Bytes()
}
