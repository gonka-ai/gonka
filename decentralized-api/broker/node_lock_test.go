package broker

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"decentralized-api/apiconfig"

	"github.com/knadh/koanf/providers/rawbytes"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestAcquireMLNode_ReturnsLockAndEndpoint(t *testing.T) {
	b := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Id: "node1", Host: "localhost", InferencePort: 8080,
		InferenceSegment: "/v1", PoCPort: 8081,
		Models:        map[string]apiconfig.ModelConfig{"model1": {}},
		MaxConcurrent: 4,
	}
	registerNodeAndSetInferenceStatus(t, b, node)

	lockID, endpoint, nodeID, err := b.AcquireMLNode(context.Background(), "model1", nil, "", nil)

	require.NoError(t, err)
	require.NotEmpty(t, lockID)
	require.Equal(t, "http://localhost:8080/v1", endpoint)
	require.Equal(t, "node1", nodeID)
}

func TestAcquireMLNode_NoNodes(t *testing.T) {
	b := NewTestBroker()

	_, _, _, err := b.AcquireMLNode(context.Background(), "model1", nil, "", nil)

	require.ErrorIs(t, err, ErrNoNodesAvailable)
}

func TestAcquireMLNode_Concurrency(t *testing.T) {
	b := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Id: "node1", Host: "localhost", InferencePort: 8080,
		InferenceSegment: "/v1", PoCPort: 8081,
		Models:        map[string]apiconfig.ModelConfig{"model1": {}},
		MaxConcurrent: 1,
	}
	registerNodeAndSetInferenceStatus(t, b, node)

	lockID, _, _, err := b.AcquireMLNode(context.Background(), "model1", nil, "", nil)
	require.NoError(t, err)

	_, _, _, err = b.AcquireMLNode(context.Background(), "model1", nil, "", nil)
	require.ErrorIs(t, err, ErrNoNodesAvailable)

	_, err = b.ReleaseMLNode(lockID, InferenceSuccess{})
	require.NoError(t, err)

	_, _, _, err = b.AcquireMLNode(context.Background(), "model1", nil, "", nil)
	require.NoError(t, err)
}

func TestReleaseMLNode_NodeBecomesAvailableAgain(t *testing.T) {
	b := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Id: "node1", Host: "localhost", InferencePort: 8080,
		InferenceSegment: "/v1", PoCPort: 8081,
		Models:        map[string]apiconfig.ModelConfig{"model1": {}},
		MaxConcurrent: 4,
	}
	registerNodeAndSetInferenceStatus(t, b, node)

	lockID, _, _, err := b.AcquireMLNode(context.Background(), "model1", nil, "", nil)
	require.NoError(t, err)

	nodeID, err := b.ReleaseMLNode(lockID, InferenceSuccess{})
	require.NoError(t, err)
	require.Equal(t, "node1", nodeID)

	_, err = b.GetNodes()
	require.NoError(t, err)

	// Node should be available again
	lockID2, _, _, err := b.AcquireMLNode(context.Background(), "model1", nil, "", nil)
	require.NoError(t, err)
	require.NotEmpty(t, lockID2)
}

func TestReleaseMLNode_UnknownLockID(t *testing.T) {
	b := NewTestBroker()

	_, err := b.ReleaseMLNode("does-not-exist", InferenceSuccess{})

	require.ErrorIs(t, err, ErrLockNotFound)
}

// Test flow:
//  1. Acquire a lock and backdate it to one second past the lock TTL.
//  2. Evict expired locks and check that the lock is gone.
//  3. Check that the node grants a new lock.
func TestEvictExpiredLocks(t *testing.T) {
	b := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Id: "node1", Host: "localhost", InferencePort: 8080,
		InferenceSegment: "/v1", PoCPort: 8081,
		Models:        map[string]apiconfig.ModelConfig{"model1": {}},
		MaxConcurrent: 1,
	}
	registerNodeAndSetInferenceStatus(t, b, node)

	lockID, _, _, err := b.AcquireMLNode(context.Background(), "model1", nil, "", nil)
	require.NoError(t, err)

	backdateLock(b, lockID, lockTTL(0, 0)+time.Second)
	b.evictExpiredLocks()

	_, err = b.ReleaseMLNode(lockID, InferenceSuccess{})
	require.ErrorIs(t, err, ErrLockNotFound)

	_, err = b.GetNodes()
	require.NoError(t, err)
	_, _, _, err = b.AcquireMLNode(context.Background(), "model1", nil, "", nil)
	require.NoError(t, err)
}

// Test flow:
//  1. Fill a node that takes one request.
//  2. Backdate the lock to the full execution timeout and evict expired locks.
//  3. Check that the node is still full and that the request releases its own lock.
func TestEvictExpiredLocks_KeepsLockOfARunningExecution(t *testing.T) {
	b := NewTestBroker()
	registerNodeAndSetInferenceStatus(t, b, apiconfig.InferenceNodeConfig{
		Id: "node1", Host: "localhost", InferencePort: 8080,
		InferenceSegment: "/v1", PoCPort: 8081,
		Models:        map[string]apiconfig.ModelConfig{"model1": {}},
		MaxConcurrent: 1,
	})
	lockID, _, _, err := b.AcquireMLNode(context.Background(), "model1", nil, "", nil)
	require.NoError(t, err)

	backdateLock(b, lockID, time.Duration(types.DefaultDevshardExecutionTimeout)*time.Second)
	b.evictExpiredLocks()
	_, err = b.GetNodes()
	require.NoError(t, err)

	_, _, _, err = b.AcquireMLNode(context.Background(), "model1", nil, "", nil)
	require.ErrorIs(t, err, ErrNoNodesAvailable)
	nodeID, err := b.ReleaseMLNode(lockID, InferenceSuccess{})
	require.NoError(t, err)
	require.Equal(t, "node1", nodeID)
}

// Test flow:
//  1. Sync an execution timeout of one hour from the chain and acquire a lock.
//  2. Backdate the lock to that timeout and evict expired locks.
//  3. Check that the request still releases its own lock.
func TestEvictExpiredLocks_FollowsSyncedExecutionTimeout(t *testing.T) {
	b := NewTestBroker()
	b.configManager.SetDevshardVersions(apiconfig.DevshardVersionsCache{ExecutionTimeout: int64(time.Hour / time.Second)})
	registerNodeAndSetInferenceStatus(t, b, apiconfig.InferenceNodeConfig{
		Id: "node1", Host: "localhost", InferencePort: 8080,
		InferenceSegment: "/v1", PoCPort: 8081,
		Models:        map[string]apiconfig.ModelConfig{"model1": {}},
		MaxConcurrent: 1,
	})
	lockID, _, _, err := b.AcquireMLNode(context.Background(), "model1", nil, "", nil)
	require.NoError(t, err)

	backdateLock(b, lockID, time.Hour)
	b.evictExpiredLocks()

	_, err = b.ReleaseMLNode(lockID, InferenceSuccess{})
	require.NoError(t, err)
}

// Test flow:
//  1. Combine a configured TTL with the execution timeout synced from the chain.
//  2. Check that the configured TTL applies only when it outlasts the longest execution.
func TestLockTTL(t *testing.T) {
	const (
		defaultTimeout = types.DefaultDevshardExecutionTimeout
		defaultTTL     = time.Duration(defaultTimeout)*time.Second + lockTTLMargin
	)
	for name, tc := range map[string]struct {
		configuredSeconds       int
		executionTimeoutSeconds int64
		want                    time.Duration
	}{
		"nothing configured or synced":           {0, 0, defaultTTL},
		"negative TTL":                           {-1, defaultTimeout, defaultTTL},
		"TTL below the execution timeout":        {1200, defaultTimeout, defaultTTL},
		"params not synced yet":                  {1200, 0, defaultTTL},
		"param lowered after escrows were made":  {1200, 600, defaultTTL},
		"param raised":                           {1200, 3600, time.Hour + lockTTLMargin},
		"configured TTL above execution timeout": {7200, defaultTimeout, 2 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, lockTTL(tc.configuredSeconds, tc.executionTimeoutSeconds))
		})
	}
}

// Test flow:
//  1. Load a configured TTL and evict expired locks three times.
//  2. Check that a raised TTL is logged once with both values, and that a TTL that applies as configured is not logged.
//  3. Sync a longer execution timeout, evict twice and check that only the changed TTL is logged.
func TestEvictExpiredLocks_LogsARaisedTTLOnce(t *testing.T) {
	const (
		defaultTTL = types.DefaultDevshardExecutionTimeout + int64(lockTTLMargin/time.Second)
		raisedTTL  = 2*types.DefaultDevshardExecutionTimeout + int64(lockTTLMargin/time.Second)
	)
	for name, tc := range map[string]struct {
		configuredSeconds int64
		wantAtFirst       []int64
		wantAfterSync     []int64
	}{
		"below the execution timeout": {1200, []int64{defaultTTL}, []int64{defaultTTL, raisedTTL}},
		"equal to the effective TTL":  {defaultTTL, nil, []int64{raisedTTL}},
		"above every timeout":         {2 * raisedTTL, nil, nil},
		"not configured":              {0, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			b := NewTestBroker()
			b.configManager.KoanProvider = rawbytes.Provider(fmt.Appendf(nil, "api:\n  node_manager_lock_ttl_seconds: %d\n", tc.configuredSeconds))
			require.NoError(t, b.configManager.Load())
			logs := captureRaisedLockTTLLogs(t)

			for range 3 {
				b.evictExpiredLocks()
			}
			require.Equal(t, tc.wantAtFirst, logs.effectiveSeconds(t, tc.configuredSeconds))

			b.configManager.SetDevshardVersions(apiconfig.DevshardVersionsCache{ExecutionTimeout: 2 * types.DefaultDevshardExecutionTimeout})
			for range 2 {
				b.evictExpiredLocks()
			}
			require.Equal(t, tc.wantAfterSync, logs.effectiveSeconds(t, tc.configuredSeconds))
		})
	}
}

type raisedLockTTLLogs struct {
	mu      sync.Mutex
	records []map[string]int64
}

func captureRaisedLockTTLLogs(t *testing.T) *raisedLockTTLLogs {
	t.Helper()
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	logs := &raisedLockTTLLogs{}
	slog.SetDefault(slog.New(logs))
	return logs
}

func (l *raisedLockTTLLogs) Enabled(context.Context, slog.Level) bool { return true }
func (l *raisedLockTTLLogs) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *raisedLockTTLLogs) WithGroup(string) slog.Handler            { return l }

func (l *raisedLockTTLLogs) Handle(_ context.Context, record slog.Record) error {
	if record.Message != raisedLockTTLMessage {
		return nil
	}
	seconds := map[string]int64{}
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Value.Kind() == slog.KindInt64 {
			seconds[attr.Key] = attr.Value.Int64()
		}
		return true
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, seconds)
	return nil
}

func (l *raisedLockTTLLogs) effectiveSeconds(t *testing.T, configuredSeconds int64) []int64 {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var effective []int64
	for _, record := range l.records {
		require.Equal(t, configuredSeconds, record["configured_seconds"])
		effective = append(effective, record["effective_seconds"])
	}
	return effective
}

func backdateLock(b *Broker, lockID string, age time.Duration) {
	b.lockMapMu.Lock()
	defer b.lockMapMu.Unlock()
	entry := b.lockMap[lockID]
	entry.createdAt = time.Now().Add(-age)
	b.lockMap[lockID] = entry
}
