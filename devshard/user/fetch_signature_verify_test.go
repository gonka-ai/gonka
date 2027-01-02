package user

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
)

type fakeFetcher struct {
	sigs map[uint32][]byte
}

func (f *fakeFetcher) Send(_ context.Context, _ host.HostRequest, _ io.Writer, _ func(*host.HostResponse)) (*host.HostResponse, error) {
	return &host.HostResponse{}, nil
}

func (f *fakeFetcher) GetSignatures(_ context.Context, _ uint64) (map[uint32][]byte, error) {
	return f.sigs, nil
}

// Test flow:
// 1. Serve arbitrary bytes as a stored signature.
// 2. Require `fetchSignature` to verify them over `StateSignatureContent` and not store them.
func TestFetchSignature_RejectsUnverifiedGarbage(t *testing.T) {
	session, _, _ := setupSession(t, 3, 100000, 10)
	ctx := context.Background()

	params := InferenceParams{
		Model:       "llama",
		Prompt:      testutil.TestPrompt,
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
		StartedAt:   1000,
	}
	_, err := session.SendInference(ctx, params)
	require.NoError(t, err)

	const hostIdx = 0
	const slot = uint32(0)
	expectedAddr := session.group[hostIdx].ValidatorAddress
	require.Equal(t, expectedAddr, session.sm.SlotAddress(slot))

	garbage := []byte("NOT-A-REAL-SIGNATURE-JUST-65-BYTES-OF-NOTHING-AT-ALL-AAAAAAAAAAAA")
	badClient := &fakeFetcher{
		sigs: map[uint32][]byte{slot: garbage},
	}

	ok := session.fetchSignature(ctx, hostIdx, 1, badClient)
	require.False(t, ok, "fetchSignature must reject bytes that don't recover to expectedAddr")

	stored := session.Signatures()[1]
	if stored != nil {
		require.Nil(t, stored[slot], "garbage bytes must not be stored under slot 0")
	}
}

// Test flow:
// 1. Recover from a snapshot only, leaving no diffs.
// 2. Require the fetched signature to be verified against the live state root.
func TestFetchSignature_LiveStateRootWhenDiffsEmpty(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 100000, 10)
	ctx := context.Background()

	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	_, err := session.SendInference(ctx, params)
	require.NoError(t, err)

	originalRoot := append([]byte(nil), session.Diffs()[0].PostStateRoot...)
	require.NotEmpty(t, originalRoot)

	const hostIdx = 1
	const slot = uint32(1)
	sigData, err := proto.Marshal(&types.StateSignatureContent{
		StateRoot: originalRoot, EscrowId: session.escrowID, Nonce: 1,
	})
	require.NoError(t, err)
	stateSig, err := hosts[hostIdx].Sign(sigData)
	require.NoError(t, err)

	session.mu.Lock()
	session.diffs = nil
	session.signatures = make(map[uint64]map[uint32][]byte)
	session.mu.Unlock()

	ok := session.fetchSignature(ctx, hostIdx, 1, &fakeFetcher{
		sigs: map[uint32][]byte{slot: stateSig},
	})
	require.True(t, ok, "fetchSignature must verify original PostStateRoot via live ComputeStateRoot when diffs are empty")
	require.Equal(t, stateSig, session.Signatures()[1][slot])
}

// Test flow:
// 1. Fetch a signature for a nonce other than the current one with no diffs.
// 2. Require the live-root fallback not to apply.
func TestFetchSignature_NoFallbackForNonCurrentNonce(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 100000, 10)
	ctx := context.Background()

	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	_, err := session.SendInference(ctx, params)
	require.NoError(t, err)

	root := append([]byte(nil), session.Diffs()[0].PostStateRoot...)
	sigData, err := proto.Marshal(&types.StateSignatureContent{
		StateRoot: root, EscrowId: session.escrowID, Nonce: 1,
	})
	require.NoError(t, err)
	stateSig, err := hosts[1].Sign(sigData)
	require.NoError(t, err)

	session.mu.Lock()
	session.diffs = nil
	session.signatures = make(map[uint64]map[uint32][]byte)
	session.nonce = 5
	session.mu.Unlock()

	ok := session.fetchSignature(ctx, 1, 1, &fakeFetcher{
		sigs: map[uint32][]byte{uint32(1): stateSig},
	})
	require.False(t, ok, "must not fall back to live root for a non-current nonce")
	require.Empty(t, session.Signatures()[1])
}

// Test flow:
// 1. Feed a garbage state signature through `ProcessResponse`.
// 2. Require it to fail with `ErrInvalidStateSig`.
func TestProcessResponse_RejectsUnverifiedGarbage(t *testing.T) {
	session, _, nonce, root := sessionWithRootForTest(t, 3)

	const hostIdx = 0
	garbage := []byte("NOT-A-REAL-SIGNATURE-JUST-65-BYTES-OF-NOTHING-AT-ALL-AAAAAAAAAAAA")

	resp := &host.HostResponse{
		Nonce:     nonce,
		StateHash: append([]byte(nil), root...),
		StateSig:  garbage,
	}

	err := session.ProcessResponse(hostIdx, resp, nonce)
	require.ErrorIs(t, err, types.ErrInvalidStateSig)
}
