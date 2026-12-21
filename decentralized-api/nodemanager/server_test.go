package nodemanager

import (
	"context"
	"errors"
	"strings"
	"testing"

	"common/nodemanager/gen"
	"decentralized-api/broker"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const testSessionKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// mockBroker implements brokerAcquirer for testing.
type mockBroker struct {
	acquireFunc   func(ctx context.Context, model string, skipNodeIDs []string) (string, string, string, error)
	releaseFunc   func(lockID string, outcome broker.InferenceResult) (string, error)
	getNodesFunc  func() ([]broker.NodeResponse, error)
	gotSessionKey string
	gotPrefixes   []uint64
}

func (m *mockBroker) AcquireMLNode(ctx context.Context, model string, skipNodeIDs []string, sessionKey string, prefixHashes []uint64) (string, string, string, error) {
	m.gotSessionKey = sessionKey
	m.gotPrefixes = prefixHashes
	return m.acquireFunc(ctx, model, skipNodeIDs)
}
func (m *mockBroker) ReleaseMLNode(lockID string, outcome broker.InferenceResult) (string, error) {
	return m.releaseFunc(lockID, outcome)
}
func (m *mockBroker) TriggerStatusQuery(_ bool) {}
func (m *mockBroker) GetNodes() ([]broker.NodeResponse, error) {
	if m.getNodesFunc == nil {
		return nil, nil
	}
	return m.getNodesFunc()
}

// Test flow:
// 1. Send AcquireMLNode with a session_key and an escrow id to a server over a recording broker.
// 2. Assert the broker received the same session key and the response carries the broker's node.
// 3. Send the same request without a session_key and assert the broker received an empty key.
func TestAcquireMLNode_PassesSessionKeyToBroker(t *testing.T) {
	mb := &mockBroker{
		acquireFunc: func(_ context.Context, _ string, _ []string) (string, string, string, error) {
			return "lock-1", "http://node", "node-1", nil
		},
	}
	srv := NewServer(mb, nil, nil)

	resp, err := srv.AcquireMLNode(context.Background(), &gen.AcquireMLNodeRequest{Model: "gpt4", EscrowId: "7", SessionKey: testSessionKey})
	require.NoError(t, err)
	require.Equal(t, testSessionKey, mb.gotSessionKey)
	require.Equal(t, "node-1", resp.NodeId)

	_, err = srv.AcquireMLNode(context.Background(), &gen.AcquireMLNodeRequest{Model: "gpt4"})
	require.NoError(t, err)
	require.Equal(t, "", mb.gotSessionKey)
}

// Test flow:
// 1. Send AcquireMLNode with a session_key and prefix_block_hashes to a server over a recording broker.
// 2. Assert the broker received the hashes in order next to the key.
// 3. Send the same request without hashes and assert the broker received none.
func TestAcquireMLNode_PassesPrefixHashesToBroker(t *testing.T) {
	mb := &mockBroker{
		acquireFunc: func(_ context.Context, _ string, _ []string) (string, string, string, error) {
			return "lock-1", "http://node", "node-1", nil
		},
	}
	srv := NewServer(mb, nil, nil)

	_, err := srv.AcquireMLNode(context.Background(), &gen.AcquireMLNodeRequest{Model: "gpt4", SessionKey: testSessionKey, PrefixBlockHashes: []uint64{7, 8, 9}})
	require.NoError(t, err)
	require.Equal(t, testSessionKey, mb.gotSessionKey)
	require.Equal(t, []uint64{7, 8, 9}, mb.gotPrefixes)

	_, err = srv.AcquireMLNode(context.Background(), &gen.AcquireMLNodeRequest{Model: "gpt4", SessionKey: testSessionKey})
	require.NoError(t, err)
	require.Empty(t, mb.gotPrefixes)
}

// Test flow:
// 1. Send AcquireMLNode with a session_key of exactly 64 lowercase hex characters and assert the broker received it unchanged.
// 2. Send keys that are not 64 lowercase hex characters: empty, 63 and 65 characters, uppercase hex, 64 non-hex characters, a short label and a 1 MiB string.
// 3. Assert for each that the acquire still succeeded and the broker received an empty key.
func TestAcquireMLNode_OnlyLowercaseHexSessionKeyIsPassed(t *testing.T) {
	mb := &mockBroker{
		acquireFunc: func(_ context.Context, _ string, _ []string) (string, string, string, error) {
			return "lock-1", "http://node", "node-1", nil
		},
	}
	srv := NewServer(mb, nil, nil)

	_, err := srv.AcquireMLNode(context.Background(), &gen.AcquireMLNodeRequest{Model: "gpt4", SessionKey: testSessionKey})
	require.NoError(t, err)
	require.Equal(t, testSessionKey, mb.gotSessionKey)

	rejected := []string{
		"",
		testSessionKey[:63],
		testSessionKey + "a",
		strings.ToUpper(testSessionKey),
		strings.Repeat("g", 64),
		"conv-42",
		strings.Repeat("a", 1<<20),
	}
	for _, key := range rejected {
		resp, err := srv.AcquireMLNode(context.Background(), &gen.AcquireMLNodeRequest{Model: "gpt4", SessionKey: key})
		require.NoError(t, err)
		require.Equal(t, "node-1", resp.NodeId)
		require.Equal(t, "", mb.gotSessionKey, "key length %d", len(key))
	}
}

func TestAcquireMLNode_Success(t *testing.T) {
	srv := NewServer(&mockBroker{
		acquireFunc: func(_ context.Context, _ string, _ []string) (string, string, string, error) {
			return "lock-abc", "http://host:8080/v1", "node-1", nil
		},
	}, nil, nil)
	resp, err := srv.AcquireMLNode(context.Background(), &gen.AcquireMLNodeRequest{Model: "gpt4"})
	require.NoError(t, err)
	require.Equal(t, "lock-abc", resp.LockId)
	require.Equal(t, "http://host:8080/v1", resp.Endpoint)
	require.Equal(t, "node-1", resp.NodeId)
}

func TestAcquireMLNode_NoNodes(t *testing.T) {
	srv := NewServer(&mockBroker{
		acquireFunc: func(_ context.Context, _ string, _ []string) (string, string, string, error) {
			return "", "", "", broker.ErrNoNodesAvailable
		},
	}, nil, nil)
	_, err := srv.AcquireMLNode(context.Background(), &gen.AcquireMLNodeRequest{Model: "gpt4"})
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
}

func TestAcquireMLNode_QueueFull(t *testing.T) {
	srv := NewServer(&mockBroker{
		acquireFunc: func(_ context.Context, _ string, _ []string) (string, string, string, error) {
			return "", "", "", errors.New("queue full")
		},
	}, nil, nil)
	_, err := srv.AcquireMLNode(context.Background(), &gen.AcquireMLNodeRequest{Model: "gpt4"})
	require.Equal(t, codes.Unavailable, status.Code(err))
}

func TestReleaseMLNode_Success(t *testing.T) {
	var gotOutcome broker.InferenceResult
	srv := NewServer(&mockBroker{
		releaseFunc: func(_ string, outcome broker.InferenceResult) (string, error) {
			gotOutcome = outcome
			return "node-1", nil
		},
	}, nil, nil)
	_, err := srv.ReleaseMLNode(context.Background(), &gen.ReleaseMLNodeRequest{
		LockId:  "lock-abc",
		Outcome: gen.ReleaseOutcome_SUCCESS,
	})
	require.NoError(t, err)
	require.IsType(t, broker.InferenceSuccess{}, gotOutcome)
}

func TestReleaseMLNode_TransportError(t *testing.T) {
	var gotOutcome broker.InferenceResult
	srv := NewServer(&mockBroker{
		releaseFunc: func(_ string, outcome broker.InferenceResult) (string, error) {
			gotOutcome = outcome
			return "node-1", nil
		},
	}, nil, nil)
	_, err := srv.ReleaseMLNode(context.Background(), &gen.ReleaseMLNodeRequest{
		LockId:  "lock-abc",
		Outcome: gen.ReleaseOutcome_TRANSPORT_ERROR,
	})
	require.NoError(t, err)
	require.IsType(t, broker.InferenceError{}, gotOutcome)
	require.False(t, gotOutcome.IsSuccess())
}

func TestReleaseMLNode_NotFound(t *testing.T) {
	srv := NewServer(&mockBroker{
		releaseFunc: func(_ string, _ broker.InferenceResult) (string, error) {
			return "", broker.ErrLockNotFound
		},
	}, nil, nil)
	_, err := srv.ReleaseMLNode(context.Background(), &gen.ReleaseMLNodeRequest{LockId: "bad"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

func TestReleaseMLNode_PaddedLockIDIsNotTrimmed(t *testing.T) {
	var got string
	srv := NewServer(&mockBroker{
		releaseFunc: func(lockID string, _ broker.InferenceResult) (string, error) {
			got = lockID
			return "", broker.ErrLockNotFound
		},
	}, nil, nil)
	_, err := srv.ReleaseMLNode(context.Background(), &gen.ReleaseMLNodeRequest{LockId: " lock-abc "})
	require.Equal(t, " lock-abc ", got)
	require.Equal(t, codes.NotFound, status.Code(err))
}

func TestListNodeCapacity_MapsBrokerNodes(t *testing.T) {
	srv := NewServer(&mockBroker{
		getNodesFunc: func() ([]broker.NodeResponse, error) {
			return []broker.NodeResponse{{
				Node: broker.Node{
					Id:            "node-1",
					MaxConcurrent: 8,
					Models: map[string]broker.ModelArgs{
						"model-a": {},
						"model-b": {},
					},
				},
				State: broker.NodeState{
					CurrentStatus: types.HardwareNodeStatus_INFERENCE,
					LockCount:     3,
				},
			}}, nil
		},
	}, nil, nil)

	resp, err := srv.ListNodeCapacity(context.Background(), &gen.ListNodeCapacityRequest{})
	require.NoError(t, err)
	require.NotZero(t, resp.ServedAtUnix)
	require.Len(t, resp.Nodes, 2)

	byModel := map[string]*gen.NodeCapacityEntry{}
	for _, e := range resp.Nodes {
		byModel[e.Model] = e
		require.Equal(t, "node-1", e.NodeId)
		require.Equal(t, int32(8), e.MaxConcurrent)
		require.Equal(t, int32(3), e.LockCount)
		require.Equal(t, types.HardwareNodeStatus_INFERENCE.String(), e.Status)
	}
	require.Contains(t, byModel, "model-a")
	require.Contains(t, byModel, "model-b")
}

func TestListNodeCapacity_EmptyBroker(t *testing.T) {
	srv := NewServer(&mockBroker{
		getNodesFunc: func() ([]broker.NodeResponse, error) {
			return []broker.NodeResponse{}, nil
		},
	}, nil, nil)
	resp, err := srv.ListNodeCapacity(context.Background(), &gen.ListNodeCapacityRequest{})
	require.NoError(t, err)
	require.Empty(t, resp.Nodes)
	require.NotZero(t, resp.ServedAtUnix)
}

func TestListNodeCapacity_NilBroker(t *testing.T) {
	srv := NewServer(nil, nil, nil)
	_, err := srv.ListNodeCapacity(context.Background(), &gen.ListNodeCapacityRequest{})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}
