package user

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
)

// gatedFetcher serves one host's state signature over GET /signatures, but only
// after `wait` is closed. It gives up when its context is cancelled first.
// `started` (optional) is closed when the first GetSignatures call begins.
type gatedFetcher struct {
	sigs      map[uint32][]byte
	wait      <-chan struct{}
	started   chan struct{}
	startOnce sync.Once
}

func (f *gatedFetcher) Send(_ context.Context, _ host.HostRequest, _ io.Writer, _ func(*host.HostResponse)) (*host.HostResponse, error) {
	return &host.HostResponse{}, nil
}

func (f *gatedFetcher) GetSignatures(ctx context.Context, _ uint64) (map[uint32][]byte, error) {
	if f.started != nil {
		f.startOnce.Do(func() { close(f.started) })
	}
	select {
	case <-f.wait:
		return f.sigs, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// surplusSession opens a numHosts session, serves nonce 1, then swaps every
// host client for a gatedFetcher holding that host's valid state signature at
// nonce 1. The last host is the "slow" one: it is gated on `slowRelease`; all
// others answer once the slow fetch has started, so it is in flight when the
// collected weight reaches quorum.
func surplusSession(t *testing.T, numHosts int, hostTimeout time.Duration, slowRelease <-chan struct{}) (*Session, uint32) {
	t.Helper()
	session, hosts, _ := setupSessionWithOptions(t, numHosts, 100000, 100, WithCollectRetry(0, 0, hostTimeout))
	_, err := session.SendInference(context.Background(), InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	})
	require.NoError(t, err)
	const nonce = uint64(1)
	root := append([]byte(nil), session.Diffs()[0].PostStateRoot...)
	sigData, err := proto.Marshal(&types.StateSignatureContent{StateRoot: root, EscrowId: session.escrowID, Nonce: nonce})
	require.NoError(t, err)

	slowStarted := make(chan struct{})
	clients := make([]HostClient, numHosts)
	for i, signer := range hosts {
		sig, err := signer.Sign(sigData)
		require.NoError(t, err)
		f := &gatedFetcher{sigs: map[uint32][]byte{uint32(i): sig}, wait: slowStarted}
		if i == numHosts-1 {
			f.wait, f.started = slowRelease, slowStarted
		}
		clients[i] = f
	}
	session.mu.Lock()
	session.signatures = make(map[uint64]map[uint32][]byte)
	session.clients = clients
	session.mu.Unlock()

	threshold := session.sm.QuorumThreshold()
	require.Less(t, int(threshold), numHosts, "test needs at least one host beyond quorum")
	require.Equal(t, numHosts-1, int(threshold), "all fast hosts together must be exactly quorum")
	return session, threshold
}

// Test flow (#2354 F-1):
//  1. Four hosts, quorum 3. Three hosts answer GET /signatures once the fourth host's fetch is in flight.
//  2. The fourth host answers only after quorum was reached (plus a margin), well within its per-host timeout.
//  3. Assert CollectSignatures keeps its signature: 4 signatures, not exactly quorum. The chain-side skip of a
//     revoked warm-key signature (#2285) needs that surplus to still settle.
func TestCollectSignatures_KeepsInFlightSignatureAfterQuorum(t *testing.T) {
	release := make(chan struct{})
	session, threshold := surplusSession(t, 4, 10*time.Second, release)

	go func() {
		for !session.HasQuorumAt(1) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)
		close(release)
	}()

	weight, gotThreshold, _ := session.CollectSignatures(context.Background(), 1)

	require.Equal(t, threshold, gotThreshold)
	require.Equal(t, uint32(4), weight, "the in-flight fetch must not be cancelled when quorum is reached")
	require.Len(t, session.Signatures()[1], 4)
}

// Test flow:
//  1. Same four hosts, but the fourth never answers.
//  2. Assert collection still ends with exactly quorum, bounded by the per-host timeout (no new retry round).
func TestCollectSignatures_SilentSurplusHostBoundedByHostTimeout(t *testing.T) {
	never := make(chan struct{})
	const hostTimeout = 300 * time.Millisecond
	session, threshold := surplusSession(t, 4, hostTimeout, never)

	start := time.Now()
	weight, _, _ := session.CollectSignatures(context.Background(), 1)
	elapsed := time.Since(start)

	require.Equal(t, threshold, weight)
	require.Len(t, session.Signatures()[1], int(threshold))
	require.Less(t, elapsed, 5*time.Second, "a silent host must only cost its per-host timeout")
}
