package user

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
)

// spareFetcher serves one host's state signature over GET /signatures and
// counts the calls. A silent fetcher blocks until its context ends.
type spareFetcher struct {
	sigs   map[uint32][]byte
	silent bool
	calls  atomic.Int32
}

func (f *spareFetcher) Send(_ context.Context, _ host.HostRequest, _ io.Writer, _ func(*host.HostResponse)) (*host.HostResponse, error) {
	return &host.HostResponse{}, nil
}

func (f *spareFetcher) GetSignatures(ctx context.Context, _ uint64) (map[uint32][]byte, error) {
	f.calls.Add(1)
	if f.silent {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.sigs, nil
}

// settledAtExactQuorum finalizes a 4-host session (quorum 3), then leaves the
// stored set at the final nonce holding exactly hosts 0..2, as after a
// collection that stopped at quorum. Every host is then served by a
// spareFetcher holding its valid signature over the final state.
func settledAtExactQuorum(t *testing.T, hostTimeout time.Duration, lastSilent bool) (*Session, uint64, []*spareFetcher) {
	t.Helper()
	session, hosts, _ := setupSessionWithOptions(t, 4, 100000, 100, WithCollectRetry(3, time.Millisecond, hostTimeout))
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := session.SendInference(ctx, InferenceParams{
			Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
		})
		require.NoError(t, err)
	}
	require.NoError(t, session.Finalize(ctx))
	require.Equal(t, types.PhaseSettlement, session.StateMachine().SnapshotState().Phase)

	finalNonce := session.Nonce()
	diffs := session.Diffs()
	root := append([]byte(nil), diffs[len(diffs)-1].PostStateRoot...)
	sigData, err := proto.Marshal(&types.StateSignatureContent{StateRoot: root, EscrowId: session.escrowID, Nonce: finalNonce})
	require.NoError(t, err)

	threshold := session.sm.QuorumThreshold()
	require.Equal(t, uint32(3), threshold)

	fetchers := make([]*spareFetcher, len(hosts))
	clients := make([]HostClient, len(hosts))
	stored := make(map[uint32][]byte)
	for i, signer := range hosts {
		sig, err := signer.Sign(sigData)
		require.NoError(t, err)
		fetchers[i] = &spareFetcher{sigs: map[uint32][]byte{uint32(i): sig}}
		clients[i] = fetchers[i]
		if uint32(i) < threshold {
			stored[uint32(i)] = sig
		}
	}
	fetchers[len(hosts)-1].silent = lastSilent

	session.mu.Lock()
	session.signatures = map[uint64]map[uint32][]byte{finalNonce: stored}
	session.clients = clients
	session.mu.Unlock()
	require.True(t, session.HasQuorumAt(finalNonce))
	return session, finalNonce, fetchers
}

// Test flow (follow-up to #2354 / #2358):
//  1. Settled 4-host session whose stored set holds exactly quorum (hosts 0..2).
//     The chain skipping one of them (revoked warm key, #2285) leaves 2 of 3.
//  2. Finalize and CollectSignatures see local quorum and ask no one, so a
//     settle retry would broadcast the same 3-signature bundle.
//  3. CollectSpareSignatures asks only host 3, which signs: 4 signatures.
func TestCollectSpareSignatures_AsksHostsMissingFromExactQuorumBundle(t *testing.T) {
	session, finalNonce, fetchers := settledAtExactQuorum(t, 10*time.Second, false)
	ctx := context.Background()

	require.NoError(t, session.Finalize(ctx))
	weight, _, _ := session.CollectSignatures(ctx, finalNonce)
	require.Equal(t, uint32(3), weight)
	require.Len(t, session.Signatures()[finalNonce], 3, "at local quorum no host is asked again")
	require.Zero(t, fetchers[3].calls.Load())

	weight, threshold, _ := session.CollectSpareSignatures(ctx, finalNonce)

	require.Equal(t, uint32(3), threshold)
	require.Equal(t, uint32(4), weight)
	require.Len(t, session.Signatures()[finalNonce], 4)
	require.Equal(t, int32(1), fetchers[3].calls.Load())
	for i := 0; i < 3; i++ {
		require.Zero(t, fetchers[i].calls.Load(), "host %d is already in the bundle", i)
	}
}

// Test flow:
//  1. Same exact-quorum session, but host 3 never answers.
//  2. The spare pass asks it once (no retry round) and returns within its
//     per-host timeout, keeping the stored quorum.
func TestCollectSpareSignatures_SilentHostAskedOnceWithinHostTimeout(t *testing.T) {
	const hostTimeout = 300 * time.Millisecond
	session, finalNonce, fetchers := settledAtExactQuorum(t, hostTimeout, true)

	start := time.Now()
	weight, _, _ := session.CollectSpareSignatures(context.Background(), finalNonce)
	elapsed := time.Since(start)

	require.Equal(t, uint32(3), weight)
	require.Len(t, session.Signatures()[finalNonce], 3)
	require.Equal(t, int32(1), fetchers[3].calls.Load(), "one attempt per host, no retry round")
	require.Less(t, elapsed, 5*time.Second)
}
