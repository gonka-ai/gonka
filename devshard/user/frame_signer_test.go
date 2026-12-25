package user

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/transport"
	"devshard/types"
)

type recordedChatFrame struct {
	chunk            []byte
	sig              []byte
	streamBytes      uint64
	tokenCount       uint64
	timestampUnixMs  int64
	eventTokenCounts []uint64
}

func newFrameSignerTestSession(t *testing.T, resolver state.WarmKeyResolver) (*Session, []*signing.Secp256k1Signer) {
	t.Helper()
	coldKeys := makeKeys(t, 3)
	userKey := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(coldKeys)
	config := testutil.DefaultConfig(len(coldKeys))
	verifier := signing.NewSecp256k1Verifier()

	sm, err := state.NewStateMachine(
		"escrow-1",
		config,
		group,
		100000,
		userKey.Address(),
		verifier,
		testutil.MustMemoryStore(t, "escrow-1", userKey.Address(), config, group, 100000),
		state.WithWarmKeyResolver(resolver),
	)
	require.NoError(t, err)

	clients := make([]HostClient, len(coldKeys))
	for i := range clients {
		clients[i] = &ErrorClient{}
	}
	session, err := NewSession(sm, userKey, "escrow-1", group, clients, verifier)
	require.NoError(t, err)
	return session, coldKeys
}

func emitSingleSigReceiptStream(t *testing.T, signer signing.Signer, inferenceID uint64, promptHash []byte) []recordedChatFrame {
	t.Helper()
	var frames []recordedChatFrame
	sink := transport.NewSignedChatFrameSink(func(chunk, sig []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, eventTokenCounts []uint64) error {
		frames = append(frames, recordedChatFrame{
			chunk:            append([]byte(nil), chunk...),
			sig:              append([]byte(nil), sig...),
			streamBytes:      streamBytes,
			tokenCount:       tokenCount,
			timestampUnixMs:  timestampUnixMs,
			eventTokenCounts: append([]uint64(nil), eventTokenCounts...),
		})
		return nil
	})
	sink.SignFrames(&host.ChatFrameSchedule{}, transport.NewChatFrameSigner(signer, "escrow-1", inferenceID, promptHash))
	_, err := sink.Write([]byte("data: {\"devshard_receipt\":{}}\n\n"))
	require.NoError(t, err)
	require.NoError(t, sink.FlushNow())
	require.NoError(t, sink.Close())

	signedFrames := 0
	for _, f := range frames {
		if len(f.sig) > 0 {
			signedFrames++
		}
	}
	require.Equal(t, 1, signedFrames, "expected a 1-signature receipt stream")
	return frames
}

func runSingleSigStreamThroughVerifier(
	t *testing.T,
	ctx context.Context,
	inferenceID uint64,
	promptHash []byte,
	frames []recordedChatFrame,
	authorizedAny func(context.Context, []string) bool,
) host.ChatFrameCheck {
	t.Helper()
	v := transport.NewChatFrameVerifier("escrow-1", inferenceID, promptHash, nil)
	v.SetAuthorizedAny(authorizedAny)

	var compressed bytes.Buffer
	for _, f := range frames {
		v.Frame(f.sig, f.streamBytes, f.tokenCount, f.timestampUnixMs, f.eventTokenCounts)
		compressed.Write(f.chunk)
	}
	gz, err := gzip.NewReader(&compressed)
	require.NoError(t, err)
	plain, err := io.ReadAll(gz)
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	v.Write(plain)
	for rest := plain; len(rest) > 0; {
		idx := bytes.Index(rest, []byte("\n\n"))
		if idx < 0 {
			break
		}
		v.NoteEvent(rest[:idx+2])
		rest = rest[idx+2:]
	}
	v.CloseWithContext(ctx)
	return v.Check()
}

func TestFrameSignerAllowedAny_ChecksLocalCandidatesBeforeWarmKeyLookup(t *testing.T) {
	var warmCalls atomic.Int64
	session, coldKeys := newFrameSignerTestSession(t, func(_, _ string) (bool, error) {
		warmCalls.Add(1)
		return false, nil
	})

	coldKey := coldKeys[0]
	promptHash := testutil.TestPromptHash[:]
	allowedAny := session.frameSignerAllowedAny(0)
	require.NotNil(t, allowedAny)

	recID1Count := 0
	for i := uint64(1); i <= 100; i++ {
		frames := emitSingleSigReceiptStream(t, coldKey, i, promptHash)
		check := runSingleSigStreamThroughVerifier(
			t,
			context.Background(),
			i,
			promptHash,
			frames,
			func(ctx context.Context, addrs []string) bool {
				require.Len(t, addrs, 2, "single-signature stream must recover two candidate addresses")
				if addrs[1] == coldKey.Address() && addrs[0] != coldKey.Address() {
					recID1Count++
				}
				return allowedAny(ctx, addrs)
			},
		)
		require.Empty(t, check.Invalid, "stream %d should verify", i)
		require.Equal(t, uint64(1), check.Signed, "stream %d should count 1 verified signature", i)
	}

	require.Positive(t, recID1Count, "expected recID == 1 streams where candidates[0] is unrelated and candidates[1] is the cold key")
	require.Zero(t, warmCalls.Load(), "honest cold-key 1-sig streams must never invoke CheckWarmKey")

	session.warmCheckMu.Lock()
	warmCacheLen := len(session.warmChecks)
	session.warmCheckMu.Unlock()
	require.Zero(t, warmCacheLen, "honest cold-key 1-sig streams must not populate Session.warmChecks")
}

func TestFrameSignerAllowedAny_CancelledContextSkipsRemoteCheck(t *testing.T) {
	var warmCalls atomic.Int64
	session, _ := newFrameSignerTestSession(t, func(_, _ string) (bool, error) {
		warmCalls.Add(1)
		return true, nil
	})

	unknownKey := testutil.MustGenerateKey(t)
	allowedAny := session.frameSignerAllowedAny(0)
	require.NotNil(t, allowedAny)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.False(t, allowedAny(ctx, []string{unknownKey.Address()}))
	require.Zero(t, warmCalls.Load(), "cancelled context must skip remote CheckWarmKey")

	promptHash := testutil.TestPromptHash[:]
	frames := emitSingleSigReceiptStream(t, unknownKey, 1, promptHash)
	check := runSingleSigStreamThroughVerifier(t, ctx, 1, promptHash, frames, allowedAny)
	require.Contains(t, check.Invalid, "not the executor")
	require.Zero(t, check.Signed)
	require.Zero(t, warmCalls.Load(), "CloseWithContext on cancelled ctx must not invoke CheckWarmKey")

	session.warmCheckMu.Lock()
	warmCacheLen := len(session.warmChecks)
	session.warmCheckMu.Unlock()
	require.Zero(t, warmCacheLen)
}

func TestWarmKeyAuthorized_NegativeCacheIsBounded(t *testing.T) {
	validWarm := testutil.MustGenerateKey(t)
	var warmCalls atomic.Int64
	var coldAddr string

	session, coldKeys := newFrameSignerTestSession(t, func(warm, cold string) (bool, error) {
		warmCalls.Add(1)
		return warm == validWarm.Address() && cold == coldAddr, nil
	})
	coldAddr = coldKeys[0].Address()

	// Seed one positive entry; negative evictions must never evict valid == true.
	require.True(t, session.warmKeyAuthorized(validWarm.Address(), coldAddr))
	require.Equal(t, int64(1), warmCalls.Load())

	for i := 0; i < 1000; i++ {
		unknown := fmt.Sprintf("gonka1unknownwarm%06d", i)
		require.False(t, session.warmKeyAuthorized(unknown, coldAddr))
	}

	session.warmCheckMu.Lock()
	cacheLen := len(session.warmChecks)
	validEntry := session.warmChecks[warmCheckKey{warm: validWarm.Address(), cold: coldAddr}]
	session.warmCheckMu.Unlock()

	require.LessOrEqual(t, cacheLen, 256+1, "negative entries in warmChecks must stay bounded to <= 256 plus valid entries")
	require.NotNil(t, validEntry, "valid warm key entry must never be evicted")
	require.True(t, validEntry.valid)

	// Valid entry must still be served from cache without another CheckWarmKey call.
	callsBefore := warmCalls.Load()
	require.True(t, session.warmKeyAuthorized(validWarm.Address(), coldAddr))
	require.Equal(t, callsBefore, warmCalls.Load())
}

type captureHostRequestClient struct {
	lastReq host.HostRequest
}

func (c *captureHostRequestClient) Send(_ context.Context, req host.HostRequest, _ io.Writer, _ func(*host.HostResponse)) (*host.HostResponse, error) {
	c.lastReq = req
	return &host.HostResponse{Nonce: req.Nonce}, nil
}

func TestFrameSignerAllowedAny_BoundAndCachedWarmKeysSkipRemoteCheck(t *testing.T) {
	boundWarm := testutil.MustGenerateKey(t)
	unboundWarm := testutil.MustGenerateKey(t)
	unrelated := testutil.MustGenerateKey(t)
	var warmCalls atomic.Int64
	var coldAddr string

	session, coldKeys := newFrameSignerTestSession(t, func(warm, cold string) (bool, error) {
		warmCalls.Add(1)
		return warm == unboundWarm.Address() && cold == coldAddr, nil
	})
	coldAddr = coldKeys[0].Address()

	// Bind boundWarm to slot 0 in SM state.
	_, bindErr := session.sm.ApplyLocal(1, []*types.DevshardTx{testutil.WarmKeyBindTx(0, boundWarm.Address(), 1)})
	require.NoError(t, bindErr)
	session.nonce = 1

	allowedAny := session.frameSignerAllowedAny(0)
	require.NotNil(t, allowedAny)

	// Pass 1: bound warm key at index 1 skips remote CheckWarmKey for index 0.
	require.True(t, allowedAny(context.Background(), []string{unrelated.Address(), boundWarm.Address()}))
	require.Zero(t, warmCalls.Load())
	session.warmCheckMu.Lock()
	require.Empty(t, session.warmChecks)
	session.warmCheckMu.Unlock()

	// First check for unboundWarm resolves via Pass 2 and populates positive cache.
	require.True(t, allowedAny(context.Background(), []string{unboundWarm.Address()}))
	require.Equal(t, int64(1), warmCalls.Load())

	// Subsequent 1-sig stream with random candidate[0] and cached valid unboundWarm[1]
	// must hit Pass 1 without calling CheckWarmKey or caching unrelated.
	anotherUnrelated := testutil.MustGenerateKey(t)
	require.True(t, allowedAny(context.Background(), []string{anotherUnrelated.Address(), unboundWarm.Address()}))
	require.Equal(t, int64(1), warmCalls.Load())
	session.warmCheckMu.Lock()
	_, cachedUnrelated := session.warmChecks[warmCheckKey{warm: anotherUnrelated.Address(), cold: coldAddr}]
	session.warmCheckMu.Unlock()
	require.False(t, cachedUnrelated)

	// Verify SendOnly wires both FrameSignerAllowed and FrameSignerAllowedAny.
	capture := &captureHostRequestClient{}
	session.clients[2] = capture
	prepared, err := session.PrepareInference(context.Background(), defaultParams)
	require.NoError(t, err)
	require.Equal(t, 2, prepared.hostIdx)
	_, err = session.SendOnly(context.Background(), prepared, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, capture.lastReq.FrameSignerAllowed)
	require.NotNil(t, capture.lastReq.FrameSignerAllowedAny)
	require.True(t, capture.lastReq.FrameSignerAllowedAny(context.Background(), []string{unrelated.Address(), coldKeys[2].Address()}))
	require.Equal(t, int64(1), warmCalls.Load())
}

func TestWarmKeyAuthorized_SweepsExpiredBeforeEvictingFresh(t *testing.T) {
	session, coldKeys := newFrameSignerTestSession(t, func(_, _ string) (bool, error) {
		return false, nil
	})
	coldAddr := coldKeys[0].Address()

	// Pre-populate 100 expired negative entries, 200 fresh negative entries, and 2 valid entries.
	now := time.Now()
	session.warmCheckMu.Lock()
	for i := 0; i < 100; i++ {
		session.warmChecks[warmCheckKey{warm: fmt.Sprintf("gonka1expired%04d", i), cold: coldAddr}] = &warmCheckResult{
			valid:   false,
			retryAt: now.Add(-time.Minute),
		}
	}
	for i := 0; i < 200; i++ {
		session.warmChecks[warmCheckKey{warm: fmt.Sprintf("gonka1fresh%04d", i), cold: coldAddr}] = &warmCheckResult{
			valid:   false,
			retryAt: now.Add(time.Minute),
		}
	}
	session.warmChecks[warmCheckKey{warm: "gonka1valid0001", cold: coldAddr}] = &warmCheckResult{valid: true}
	session.warmChecks[warmCheckKey{warm: "gonka1valid0002", cold: coldAddr}] = &warmCheckResult{valid: true}
	session.warmCheckMu.Unlock()

	// Trigger one more negative check: expired entries must be swept first so
	// all 200 fresh negative entries and both valid entries stay intact.
	require.False(t, session.warmKeyAuthorized("gonka1trigger", coldAddr))

	session.warmCheckMu.Lock()
	defer session.warmCheckMu.Unlock()
	require.Equal(t, 200+1+2, len(session.warmChecks))
	for i := 0; i < 100; i++ {
		_, ok := session.warmChecks[warmCheckKey{warm: fmt.Sprintf("gonka1expired%04d", i), cold: coldAddr}]
		require.False(t, ok, "expired negative entry %d should be swept", i)
	}
	for i := 0; i < 200; i++ {
		_, ok := session.warmChecks[warmCheckKey{warm: fmt.Sprintf("gonka1fresh%04d", i), cold: coldAddr}]
		require.True(t, ok, "fresh negative entry %d should be retained", i)
	}
	require.True(t, session.warmChecks[warmCheckKey{warm: "gonka1valid0001", cold: coldAddr}].valid)
	require.True(t, session.warmChecks[warmCheckKey{warm: "gonka1valid0002", cold: coldAddr}].valid)
}

func TestFrameSignerAllowedAny_CancelledContextUnblocksInFlightWait(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	session, _ := newFrameSignerTestSession(t, func(_, _ string) (bool, error) {
		close(started)
		<-release
		return true, nil
	})

	unknown := testutil.MustGenerateKey(t)
	allowedAny := session.frameSignerAllowedAny(0)

	doneFirst := make(chan bool, 1)
	go func() {
		doneFirst <- allowedAny(context.Background(), []string{unknown.Address()})
	}()
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	releaseWait := make(chan struct{})
	session.onWarmCheckWait = func() {
		close(entered)
		<-releaseWait
	}
	doneSecond := make(chan bool, 1)
	go func() {
		doneSecond <- allowedAny(ctx, []string{unknown.Address()})
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("second call never reached the in-flight warm-key wait")
	}
	cancel()
	close(releaseWait)

	select {
	case ok := <-doneSecond:
		require.False(t, ok)
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("cancelled context blocked on in-flight CheckWarmKey")
	}

	close(release)
	require.True(t, <-doneFirst)
}

// Test flow:
//  1. Ask warm-key authorization on a cancellable context and on an uncancellable context, with a lookup that fails once and then succeeds.
//  2. Assert the first answer is false, the second answer is true, and the lookup ran twice.
func TestWarmKeyAuthorized_LookupErrorIsNotCached(t *testing.T) {
	cancellable, cancel := context.WithCancel(context.Background())
	defer cancel()
	for name, ctx := range map[string]context.Context{
		"uncancellable": context.Background(),
		"cancellable":   cancellable,
	} {
		t.Run(name, func(t *testing.T) {
			warm := testutil.MustGenerateKey(t)
			var calls atomic.Int64
			session, coldKeys := newFrameSignerTestSession(t, func(_, _ string) (bool, error) {
				if calls.Add(1) == 1 {
					return false, errors.New("timeout")
				}
				return true, nil
			})

			require.False(t, session.warmKeyAuthorizedContext(ctx, warm.Address(), coldKeys[0].Address()))
			require.True(t, session.warmKeyAuthorizedContext(ctx, warm.Address(), coldKeys[0].Address()))
			require.Equal(t, int64(2), calls.Load())
		})
	}
}

// Test flow:
//  1. Start a warm-key lookup that blocks, then cancel its context.
//  2. Assert the cancelled call returns false without waiting for the lookup to finish.
//  3. Release the lookup and assert a later authorization of the same warm key succeeds.
func TestWarmKeyAuthorized_CancelUnblocksTheLookup(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	session, coldKeys := newFrameSignerTestSession(t, func(_, _ string) (bool, error) {
		close(started)
		<-release
		return true, nil
	})
	warm := testutil.MustGenerateKey(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan bool, 1)
	go func() {
		done <- session.warmKeyAuthorizedContext(ctx, warm.Address(), coldKeys[0].Address())
	}()
	<-started
	cancel()
	select {
	case ok := <-done:
		require.False(t, ok)
	case <-time.After(time.Second):
		close(release)
		t.Fatal("cancelled context blocked on CheckWarmKey")
	}
	close(release)
	require.True(t, session.warmKeyAuthorized(warm.Address(), coldKeys[0].Address()))
}
