package inference

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mlnodeclient "common/nodemanager"
	nmgen "common/nodemanager/gen"
	"devshard/observability"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	otelcodes "go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type engineMockNM struct {
	nmgen.UnimplementedNodeManagerServer
	acquireFunc func(ctx context.Context, req *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error)
	releaseFunc func(ctx context.Context, req *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error)
}

func (m *engineMockNM) AcquireMLNode(ctx context.Context, req *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
	return m.acquireFunc(ctx, req)
}

func (m *engineMockNM) ReleaseMLNode(ctx context.Context, req *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
	if m.releaseFunc != nil {
		return m.releaseFunc(ctx, req)
	}
	return &nmgen.ReleaseMLNodeResponse{}, nil
}

func startEngineMLClient(t *testing.T, srv *engineMockNM) *mlnodeclient.Client {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	grpcSrv := grpc.NewServer()
	nmgen.RegisterNodeManagerServer(grpcSrv, srv)
	go grpcSrv.Serve(lis)
	t.Cleanup(grpcSrv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return mlnodeclient.ClientForTest(nmgen.NewNodeManagerClient(conn))
}

func newTestEngine(ml *mlnodeclient.Client, mgr *mlnodeclient.Manager, capacity *mlnodeclient.Cache) *Engine {
	return &Engine{
		validationBudget: newValidationBudget(defaultValidationCreditTTL),
		mlClient:         ml,
		mgr:              mgr,
		capacity:         capacity,
		httpClient:       http.DefaultClient,
	}
}

func TestDoWithLockedNode_GRPCSuccessObserves(t *testing.T) {
	var releases atomic.Int32
	mlHits := atomic.Int32{}
	var gotEscrowID string

	mlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mlHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(mlSrv.Close)

	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, req *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			assert.Equal(t, "model-a", req.Model)
			gotEscrowID = req.EscrowId
			return &nmgen.AcquireMLNodeResponse{
				LockId:   "lock-1",
				Endpoint: mlSrv.URL,
				NodeId:   "node-1",
			}, nil
		},
		releaseFunc: func(_ context.Context, req *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
			releases.Add(1)
			assert.Equal(t, "lock-1", req.LockId)
			assert.Equal(t, nmgen.ReleaseOutcome_SUCCESS, req.Outcome)
			return &nmgen.ReleaseMLNodeResponse{}, nil
		},
	})

	mgr := mlnodeclient.NewManager(time.Hour)
	eng := newTestEngine(ml, mgr, nil)

	resp, err := eng.doWithLockedNode(context.Background(), observability.PathExecute, "model-a", "42",
		func(endpoint string) (*http.Response, error) {
			return http.Get(endpoint)
		})
	require.NoError(t, err)
	require.NotNil(t, resp)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	assert.Equal(t, "42", gotEscrowID)
	assert.Equal(t, int32(1), mlHits.Load())
	assert.Equal(t, int32(1), releases.Load())

	// Passive observe: node is in the cache for fallback.
	endpoint, nodeID, ok := mgr.PickNode("model-a", nil)
	require.True(t, ok)
	assert.Equal(t, "node-1", nodeID)
	assert.Equal(t, mlSrv.URL, endpoint)
}

// recordEngineSpans installs a recording tracer provider for the duration of a test.
func recordEngineSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	return recorder
}

func engineSpanByName(spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	for _, s := range spans {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

func engineSpanAttr(span sdktrace.ReadOnlySpan, key string) string {
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.Emit()
		}
	}
	return ""
}

// TestDoWithLockedNode_EmitsMLNodeSpans covers T5a: the dapi hop and the ML
// HTTP call hang off the caller's trace, so a request's node selection is
// visible in Tempo rather than only in metrics.
func TestDoWithLockedNode_EmitsMLNodeSpans(t *testing.T) {
	recorder := recordEngineSpans(t)

	mlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(mlSrv.Close)

	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return &nmgen.AcquireMLNodeResponse{LockId: "lock-1", Endpoint: mlSrv.URL, NodeId: "node-1"}, nil
		},
	})
	eng := newTestEngine(ml, mlnodeclient.NewManager(time.Hour), nil)

	ctx, caller := otel.Tracer("test").Start(context.Background(), "caller")
	resp, err := eng.doWithLockedNode(ctx, observability.PathExecute, "model-a", "42",
		func(endpoint string) (*http.Response, error) { return http.Get(endpoint) })
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	caller.End()

	spans := recorder.Ended()
	acquire := engineSpanByName(spans, "devshardd.mlnode.acquire")
	require.NotNil(t, acquire, "missing acquire span")
	assert.Equal(t, caller.SpanContext().TraceID(), acquire.SpanContext().TraceID())
	assert.Equal(t, "node-1", engineSpanAttr(acquire, "mlnode.node.id"))
	assert.Equal(t, mlSrv.URL, engineSpanAttr(acquire, "mlnode.endpoint"))
	assert.Equal(t, "lock-1", engineSpanAttr(acquire, "mlnode.lock_id"))
	assert.Equal(t, "model-a", engineSpanAttr(acquire, "model"))

	release := engineSpanByName(spans, "devshardd.mlnode.release")
	require.NotNil(t, release, "missing release span")
	assert.Equal(t, caller.SpanContext().TraceID(), release.SpanContext().TraceID())
	assert.Equal(t, "SUCCESS", engineSpanAttr(release, "mlnode.release_outcome"))
	assert.Equal(t, "lock-1", engineSpanAttr(release, "mlnode.lock_id"))
}

// TestDoWithLockedNode_AcquireFailureMarksSpan keeps a failed acquire visible
// in the trace instead of leaving a silently OK span.
func TestDoWithLockedNode_AcquireFailureMarksSpan(t *testing.T) {
	recorder := recordEngineSpans(t)

	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return nil, status.Error(codes.ResourceExhausted, "no nodes available")
		},
	})
	eng := newTestEngine(ml, mlnodeclient.NewManager(time.Hour), nil)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := eng.doWithLockedNode(ctx, observability.PathExecute, "model-a", "",
		func(endpoint string) (*http.Response, error) { return http.Get(endpoint) })
	require.Error(t, err)

	acquire := engineSpanByName(recorder.Ended(), "devshardd.mlnode.acquire")
	require.NotNil(t, acquire, "a failed acquire must still leave a span")
	assert.Equal(t, otelcodes.Error, acquire.Status().Code)
	assert.Nil(t, engineSpanByName(recorder.Ended(), "devshardd.mlnode.release"),
		"nothing was locked, so nothing may be released")
}

func TestDoWithLockedNodeKeepsSlotUntilStreamingBodyCompletes(t *testing.T) {
	firstChunkWritten := make(chan struct{})
	finishFirstBody := make(chan struct{})
	var finishBodyOnce sync.Once
	finishBody := func() { finishBodyOnce.Do(func() { close(finishFirstBody) }) }
	responseReady := make(chan struct{})

	mlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: first\n\n"))
		w.(http.Flusher).Flush()
		close(firstChunkWritten)
		<-finishFirstBody
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(func() {
		finishBody()
		mlSrv.Close()
	})

	var releaseCalls atomic.Int32
	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return &nmgen.AcquireMLNodeResponse{LockId: "lock-1", Endpoint: mlSrv.URL, NodeId: "node-1"}, nil
		},
		releaseFunc: func(context.Context, *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
			releaseCalls.Add(1)
			return &nmgen.ReleaseMLNodeResponse{}, nil
		},
	})
	eng := newTestEngine(ml, mlnodeclient.NewManager(time.Hour), nil)
	firstDone := make(chan error, 1)
	go func() {
		resp, err := eng.executeMLRequest(context.Background(), "model-a", "42", []byte(`{"stream":true}`))
		if err == nil {
			close(responseReady)
			_, err = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		firstDone <- err
	}()

	select {
	case <-firstChunkWritten:
	case <-time.After(5 * time.Second):
		t.Fatal("first stream did not produce a chunk")
	}
	select {
	case <-responseReady:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP response headers were not returned")
	}
	if got := releaseCalls.Load(); got != 0 {
		finishBody()
		select {
		case <-firstDone:
		case <-time.After(5 * time.Second):
			t.Fatal("first stream did not stop after releasing the body")
		}
		t.Fatalf("slot was released before the streaming body completed: releases=%d", got)
	}
	finishBody()
	select {
	case err := <-firstDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("first stream did not finish")
	}
	require.Equal(t, int32(1), releaseCalls.Load())
}

func TestDoWithLockedNode_UnavailableFallsBack(t *testing.T) {
	var acquires, releases atomic.Int32
	mlHits := atomic.Int32{}

	mlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mlHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(mlSrv.Close)

	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			acquires.Add(1)
			return nil, status.Error(codes.Unavailable, "dapi down")
		},
		releaseFunc: func(_ context.Context, _ *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
			releases.Add(1)
			return &nmgen.ReleaseMLNodeResponse{}, nil
		},
	})

	mgr := mlnodeclient.NewManager(time.Hour)
	mgr.Observe("model-a", "node-1", mlSrv.URL)
	eng := newTestEngine(ml, mgr, nil)

	resp, err := eng.doWithLockedNode(context.Background(), observability.PathExecute, "model-a", "",
		func(endpoint string) (*http.Response, error) {
			return http.Get(endpoint)
		})
	require.NoError(t, err)
	require.NotNil(t, resp)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	assert.Equal(t, int32(1), acquires.Load())
	assert.Equal(t, int32(0), releases.Load(), "fallback must not Release")
	assert.Equal(t, int32(1), mlHits.Load())
}

// Test flow:
//  1. The first Acquire fails while the local fallback is full.
//  2. On retry the cache shows a free slot, but dapi is back and reports ResourceExhausted.
//  3. Check that dapi gets the full retry budget and the cached node is never called.
func TestDoWithLockedNode_ResourceExhaustedDoesNotFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dapi := &engineMockNM{}
		eng := newFullFallbackEngine(dapi)
		var acquires int
		dapi.acquireFunc = func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			acquires++
			if acquires == 1 {
				return nil, status.Error(codes.Unavailable, "dapi down")
			}
			if acquires == 2 {
				eng.capacity.ApplyPollForTest([]*nmgen.NodeCapacityEntry{
					{NodeId: "node-1", Model: "model-a", MaxConcurrent: 4},
				})
				require.Equal(t, 1, eng.capacity.AvailableSlots("node-1"))
			}
			return nil, status.Error(codes.ResourceExhausted, "no nodes available")
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		resp, err := eng.doWithLockedNode(ctx, observability.PathExecute, "model-a", "", func(string) (*http.Response, error) {
			t.Fatal("must not use the cached node on ResourceExhausted")
			return nil, nil
		})
		require.ErrorIs(t, err, mlnodeclient.ErrNoNodesAvailable)
		assert.Nil(t, resp)
		assert.Equal(t, maxAcquireAttempts+1, acquires)
	})
}

func TestDoWithLockedNode_FallbackRotatesOn5xx(t *testing.T) {
	var hits1, hits2 atomic.Int32

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits1.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(bad.Close)

	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits2.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(good.Close)

	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return nil, status.Error(codes.Unavailable, "dapi down")
		},
	})

	mgr := mlnodeclient.NewManager(time.Hour)
	mgr.Observe("model-a", "node-bad", bad.URL)
	mgr.Observe("model-a", "node-good", good.URL)
	eng := newTestEngine(ml, mgr, nil)

	resp, err := eng.doWithLockedNode(context.Background(), observability.PathExecute, "model-a", "",
		func(endpoint string) (*http.Response, error) {
			return http.Get(endpoint)
		})
	require.NoError(t, err)
	require.NotNil(t, resp)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	assert.Equal(t, int32(1), hits1.Load())
	assert.Equal(t, int32(1), hits2.Load())
}

func TestDoWithLockedNode_FallbackEmptyCacheFails(t *testing.T) {
	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return nil, status.Error(codes.Unavailable, "dapi down")
		},
	})

	mgr := mlnodeclient.NewManager(time.Hour)
	eng := newTestEngine(ml, mgr, nil)

	resp, err := eng.doWithLockedNode(context.Background(), observability.PathExecute, "model-a", "",
		func(endpoint string) (*http.Response, error) {
			return http.Get(endpoint)
		})
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "no cached nodes")
}

func TestShouldFallback(t *testing.T) {
	assert.True(t, shouldFallback(mlnodeclient.ErrUnavailable))
	assert.True(t, shouldFallback(status.Error(codes.Unavailable, "x")))
	assert.True(t, shouldFallback(status.Error(codes.DeadlineExceeded, "timeout")))
	assert.False(t, shouldFallback(mlnodeclient.ErrNoNodesAvailable))
	assert.False(t, shouldFallback(status.Error(codes.ResourceExhausted, "x")))
	assert.False(t, shouldFallback(status.Error(codes.Internal, "x")))
}

func TestFallback_RespectsLocalInFlight(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	mlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		time.Sleep(40 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(mlSrv.Close)

	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return nil, status.Error(codes.Unavailable, "dapi down")
		},
	})

	now := time.Unix(1_700_000_000, 0)
	capacity := mlnodeclient.NewCache(nil, mlnodeclient.CacheOptions{
		Now: func() time.Time { return now },
		ActiveLoad: func() (map[uint64]float64, time.Time) {
			return map[uint64]float64{}, now // fresh → floor divisor 4
		},
	})
	// MaxConcurrent=4, divisor=4 → EffectiveMax=1; LockCount=0 → 1 local slot.
	capacity.ApplyPollForTest([]*nmgen.NodeCapacityEntry{
		{NodeId: "node-1", Model: "model-a", MaxConcurrent: 4, LockCount: 0},
	})
	require.True(t, capacity.HasObservedCapacity())
	require.Equal(t, 1, capacity.EffectiveMax("node-1"))

	mgr := mlnodeclient.NewManager(time.Hour)
	mgr.Observe("model-a", "node-1", mlSrv.URL)
	eng := newTestEngine(ml, mgr, capacity)

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := eng.doWithLockedNode(context.Background(), observability.PathExecute, "model-a", "",
				func(endpoint string) (*http.Response, error) {
					return http.Get(endpoint)
				})
			if err != nil {
				errCh <- err
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), maxInFlight.Load(), "fallback in-flight must be capped at EffectiveMax")
}

func TestFallback_NoCapacityUnbounded(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	mlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		once.Do(func() { close(started) })
		<-release
		inFlight.Add(-1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(mlSrv.Close)

	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return nil, status.Error(codes.Unavailable, "dapi down")
		},
	})

	// Old DAPI: capacity never observed → unbounded fallback.
	capacity := mlnodeclient.NewCache(nil, mlnodeclient.CacheOptions{})
	capacity.SetUnsupportedForTest()
	require.False(t, capacity.HasObservedCapacity())

	mgr := mlnodeclient.NewManager(time.Hour)
	mgr.Observe("model-a", "node-1", mlSrv.URL)
	eng := newTestEngine(ml, mgr, capacity)

	const workers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := eng.doWithLockedNode(context.Background(), observability.PathExecute, "model-a", "",
				func(endpoint string) (*http.Response, error) {
					return http.Get(endpoint)
				})
			if err != nil {
				errCh <- err
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("workers did not reach ML server")
	}
	require.Eventually(t, func() bool {
		return maxInFlight.Load() >= 2
	}, time.Second, 5*time.Millisecond, "without capacity bound, concurrent fallback must proceed")
	close(release)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	assert.GreaterOrEqual(t, maxInFlight.Load(), int32(2))
}

func TestFallback_UnknownNodeBounded(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	mlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		time.Sleep(40 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(mlSrv.Close)

	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return nil, status.Error(codes.Unavailable, "dapi down")
		},
	})

	now := time.Unix(1_700_000_000, 0)
	capacity := mlnodeclient.NewCache(nil, mlnodeclient.CacheOptions{
		Now: func() time.Time { return now },
		ActiveLoad: func() (map[uint64]float64, time.Time) {
			return map[uint64]float64{}, now // fresh → floor divisor 4
		},
		UnknownMaxConcurrent: 4, // 4/4 → 1 synthetic slot
	})
	// Capacity has been observed (for some other node) so limit==true, but the
	// node PickNode serves was never reported → capacity-unknown.
	capacity.ApplyPollForTest([]*nmgen.NodeCapacityEntry{
		{NodeId: "other", Model: "model-a", MaxConcurrent: 40, LockCount: 0},
	})
	require.True(t, capacity.HasObservedCapacity())
	_, known := capacity.Get("node-ghost")
	require.False(t, known)

	mgr := mlnodeclient.NewManager(time.Hour)
	mgr.Observe("model-a", "node-ghost", mlSrv.URL)
	eng := newTestEngine(ml, mgr, capacity)

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := eng.doWithLockedNode(context.Background(), observability.PathExecute, "model-a", "",
				func(endpoint string) (*http.Response, error) {
					return http.Get(endpoint)
				})
			if err != nil {
				errCh <- err
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), maxInFlight.Load(), "capacity-unknown node must be bounded, not unbounded")
}

func TestDoWithLockedNodeReleasesABrokenStreamAsTransportErrorOnce(t *testing.T) {
	mlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: first\n\n"))
		w.(http.Flusher).Flush()
		// Drop the connection mid-stream, before the last chunk.
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(mlSrv.Close)

	var releases, outcome atomic.Int32
	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return &nmgen.AcquireMLNodeResponse{LockId: "lock-1", Endpoint: mlSrv.URL, NodeId: "node-1"}, nil
		},
		releaseFunc: func(_ context.Context, req *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
			releases.Add(1)
			outcome.Store(int32(req.Outcome))
			return &nmgen.ReleaseMLNodeResponse{}, nil
		},
	})
	eng := newTestEngine(ml, mlnodeclient.NewManager(time.Hour), nil)

	resp, err := eng.executeMLRequest(context.Background(), "model-a", "42", []byte(`{"stream":true}`))
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.Error(t, err, "the stream was cut before its last chunk")
	require.Eventually(t, func() bool { return releases.Load() == 1 }, time.Second, time.Millisecond)

	_ = resp.Body.Close()
	_ = resp.Body.Close()
	require.Equal(t, int32(1), releases.Load(), "a second Close must not release again")
	require.Equal(t, nmgen.ReleaseOutcome_TRANSPORT_ERROR, nmgen.ReleaseOutcome(outcome.Load()))
}

func TestDoWithLockedNodeReleasesAStreamWhoseRequestWasCancelled(t *testing.T) {
	finish := make(chan struct{})
	var finishOnce sync.Once
	mlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: first\n\n"))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-finish:
		}
	}))
	t.Cleanup(func() {
		finishOnce.Do(func() { close(finish) })
		mlSrv.Close()
	})

	var releases, outcome atomic.Int32
	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return &nmgen.AcquireMLNodeResponse{LockId: "lock-1", Endpoint: mlSrv.URL, NodeId: "node-1"}, nil
		},
		releaseFunc: func(_ context.Context, req *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
			releases.Add(1)
			outcome.Store(int32(req.Outcome))
			return &nmgen.ReleaseMLNodeResponse{}, nil
		},
	})
	eng := newTestEngine(ml, mlnodeclient.NewManager(time.Hour), nil)

	ctx, cancel := context.WithCancel(context.Background())
	resp, err := eng.executeMLRequest(ctx, "model-a", "42", []byte(`{"stream":true}`))
	require.NoError(t, err)
	_, err = resp.Body.Read(make([]byte, 64))
	require.NoError(t, err)

	cancel()
	_, err = io.Copy(io.Discard, resp.Body)
	require.Error(t, err, "the cancelled request cuts the stream")
	_ = resp.Body.Close()

	// The release RPC must not inherit the cancelled request context.
	require.Equal(t, int32(1), releases.Load())
	require.Equal(t, nmgen.ReleaseOutcome_SUCCESS, nmgen.ReleaseOutcome(outcome.Load()),
		"a client that left is not the node's failure")
}

func TestFallback_HoldsLocalSlotUntilBodyClosed(t *testing.T) {
	finish := make(chan struct{})
	var finishOnce sync.Once
	finishBody := func() { finishOnce.Do(func() { close(finish) }) }
	mlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: first\n\n"))
		w.(http.Flusher).Flush()
		<-finish
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(func() {
		finishBody()
		mlSrv.Close()
	})

	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return nil, status.Error(codes.Unavailable, "dapi down")
		},
	})

	now := time.Unix(1_700_000_000, 0)
	capacity := mlnodeclient.NewCache(nil, mlnodeclient.CacheOptions{
		Now: func() time.Time { return now },
		ActiveLoad: func() (map[uint64]float64, time.Time) {
			return map[uint64]float64{}, now
		},
	})
	// MaxConcurrent=4, divisor=4 → one local slot.
	capacity.ApplyPollForTest([]*nmgen.NodeCapacityEntry{
		{NodeId: "node-1", Model: "model-a", MaxConcurrent: 4, LockCount: 0},
	})
	require.Equal(t, 1, capacity.AvailableSlots("node-1"))

	mgr := mlnodeclient.NewManager(time.Hour)
	mgr.Observe("model-a", "node-1", mlSrv.URL)
	eng := newTestEngine(ml, mgr, capacity)

	resp, err := eng.doWithLockedNode(context.Background(), observability.PathExecute, "model-a", "",
		func(endpoint string) (*http.Response, error) {
			return http.Get(endpoint)
		})
	require.NoError(t, err)
	assert.Equal(t, 0, capacity.AvailableSlots("node-1"), "the slot is held while the body streams")

	finishBody()
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_ = resp.Body.Close()
	assert.Equal(t, 1, capacity.AvailableSlots("node-1"), "closing the body frees the slot once")
}

// inProcessNM calls the mock without a network, so a test can run in a synctest bubble.
type inProcessNM struct {
	nmgen.NodeManagerClient
	srv *engineMockNM
}

func (c inProcessNM) AcquireMLNode(ctx context.Context, req *nmgen.AcquireMLNodeRequest, _ ...grpc.CallOption) (*nmgen.AcquireMLNodeResponse, error) {
	return c.srv.AcquireMLNode(ctx, req)
}

func (c inProcessNM) ReleaseMLNode(ctx context.Context, req *nmgen.ReleaseMLNodeRequest, _ ...grpc.CallOption) (*nmgen.ReleaseMLNodeResponse, error) {
	return c.srv.ReleaseMLNode(ctx, req)
}

// Test flow:
//  1. A local stream fills one node during a three-minute outage and the other node fails.
//  2. Check the retry intervals while the request waits past the normal Acquire attempt limit.
//  3. When dapi recovers, check that the failed node stays excluded and the new lock is released once.
func TestFallback_FullAsksDapiAgain(t *testing.T) {
	const (
		model    = "model-a"
		busyNode = "node-busy"
		badNode  = "node-bad"
		outage   = 3 * time.Minute
	)
	synctest.Test(t, func(t *testing.T) {
		backAt := time.Now().Add(outage)
		var previous time.Time
		var acquires, failures, releases int
		dapi := &engineMockNM{
			acquireFunc: func(_ context.Context, req *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
				if !previous.IsZero() {
					delay := time.Since(previous)
					require.GreaterOrEqual(t, delay, fallbackReacquireAfter-fallbackReacquireJitter)
					require.LessOrEqual(t, delay, fallbackReacquireAfter+fallbackReacquireJitter)
					require.Equal(t, []string{badNode}, req.ExcludedNodes)
				}
				previous = time.Now()
				acquires++
				if time.Now().Before(backAt) {
					return nil, status.Error(codes.Unavailable, "dapi down")
				}
				return &nmgen.AcquireMLNodeResponse{LockId: "lock-1", NodeId: busyNode, Endpoint: busyNode}, nil
			},
			releaseFunc: func(_ context.Context, req *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
				releases++
				assert.Equal(t, "lock-1", req.LockId)
				return &nmgen.ReleaseMLNodeResponse{}, nil
			},
		}
		mgr := mlnodeclient.NewManager(time.Hour)
		mgr.Observe(model, busyNode, busyNode)
		mgr.Observe(model, badNode, badNode)
		capacity := mlnodeclient.NewCache(nil, mlnodeclient.CacheOptions{})
		capacity.ApplyPollForTest([]*nmgen.NodeCapacityEntry{
			{NodeId: busyNode, Model: model, MaxConcurrent: 4},
			{NodeId: badNode, Model: model, MaxConcurrent: 16},
		})
		capacity.MarkStaleForTest()
		require.True(t, capacity.TryAcquire(busyNode, model))
		defer capacity.Release(busyNode, model)
		require.Zero(t, capacity.AvailableSlots(busyNode))
		eng := newTestEngine(mlnodeclient.ClientForTest(inProcessNM{srv: dapi}), mgr, capacity)

		ctx, cancel := context.WithTimeout(t.Context(), outage+5*time.Second)
		defer cancel()
		resp, err := eng.doWithLockedNode(ctx, observability.PathExecute, model, "", func(endpoint string) (*http.Response, error) {
			if endpoint == badNode {
				failures++
				return nil, errors.New("connection refused")
			}
			require.Equal(t, busyNode, endpoint)
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Greater(t, acquires, maxAcquireAttempts)
		assert.Equal(t, 1, failures)
		assert.Equal(t, 1, releases)
		assert.LessOrEqual(t, time.Since(backAt), fallbackReacquireAfter+fallbackReacquireJitter)
	})
}

func newFullFallbackEngine(dapi *engineMockNM) *Engine {
	mgr := mlnodeclient.NewManager(time.Hour)
	mgr.Observe("model-a", "node-1", "cached")
	capacity := mlnodeclient.NewCache(nil, mlnodeclient.CacheOptions{})
	capacity.ApplyPollForTest([]*nmgen.NodeCapacityEntry{
		{NodeId: "node-1", Model: "model-a", MaxConcurrent: 4, LockCount: 1},
	})
	return newTestEngine(mlnodeclient.ClientForTest(inProcessNM{srv: dapi}), mgr, capacity)
}

// Test flow:
//  1. Keep dapi unavailable and the local slot full through one retry.
//  2. Cancel midway through the next local wait and check that the validation credit is returned immediately.
func TestFallback_CancelWhileFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		var cancelAt time.Time
		var acquires int
		eng := newFullFallbackEngine(&engineMockNM{
			acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
				acquires++
				if acquires == 2 {
					cancelAt = time.Now().Add(fallbackSlotWait / 2)
					time.AfterFunc(fallbackSlotWait/2, cancel)
				}
				return nil, status.Error(codes.Unavailable, "dapi down")
			},
		})

		eng.earnValidationCredit(ctx, "model-a")
		resp, err := eng.doWithLockedNode(ctx, observability.PathValidate, "model-a", "", func(string) (*http.Response, error) {
			t.Fatal("no local slot was free")
			return nil, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, resp)
		assert.Equal(t, 2, acquires)
		assert.Equal(t, cancelAt, time.Now())
		assert.True(t, eng.creditAvailable("model-a"))
	})
}

// Test flow:
//  1. A stale poll lets a local stream occupy the only fallback slot.
//  2. While a second request waits, a fresh poll reports a broker lock and the first stream ends.
//  3. Only the next poll frees the slot. The waiter takes it before another Acquire and holds it until Close.
func TestFallback_RefreshCapacityWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var acquires int
		eng := newFullFallbackEngine(&engineMockNM{
			acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
				acquires++
				return nil, status.Error(codes.Unavailable, "dapi down")
			},
		})
		capacity := eng.capacity
		capacity.MarkStaleForTest()
		require.True(t, capacity.TryAcquire("node-1", "model-a"))
		poll := func(locks int32) {
			capacity.ApplyPollForTest([]*nmgen.NodeCapacityEntry{
				{NodeId: "node-1", Model: "model-a", MaxConcurrent: 4, LockCount: locks},
			})
		}
		start := time.Now()
		time.AfterFunc(fallbackSlotWait/2, func() {
			poll(1)
			capacity.Release("node-1", "model-a")
		})
		time.AfterFunc(fallbackSlotWait+fallbackSlotWait/2, func() { poll(0) })

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		resp, err := eng.doWithLockedNode(ctx, observability.PathExecute, "model-a", "", func(endpoint string) (*http.Response, error) {
			require.Equal(t, "cached", endpoint)
			require.Equal(t, 2*fallbackSlotWait, time.Since(start))
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(http.NoBody)}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, acquires)
		assert.Zero(t, capacity.AvailableSlots("node-1"))
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, 1, capacity.AvailableSlots("node-1"))
	})
}
