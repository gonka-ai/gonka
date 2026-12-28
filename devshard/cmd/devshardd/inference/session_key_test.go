package inference

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"common/chain"
	mlnodeclient "common/nodemanager"
	nmgen "common/nodemanager/gen"
	"devshard"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type acquiredWith struct {
	sessionKey string
	excluded   int
}

// Test flow:
//  1. Start a node manager that records each Acquire and an ML node that answers 503 once and then a completion.
//  2. Execute a request carrying a session key: expect two acquisitions, the retry excluding the failed node, both with the key.
//  3. Dispatch a validation: expect its acquisition to carry no key, since a validation is started from state and no gateway request reaches it.
//  4. Execute a request with no session key: expect its acquisition to carry none.
func TestTheSessionKeyReachesEveryAcquireOfItsExecution(t *testing.T) {
	var failedOnce atomic.Bool
	mlNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failedOnce.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":1}}`)
	}))
	t.Cleanup(mlNode.Close)
	var mu sync.Mutex
	var acquisitions []acquiredWith
	taken := func() []acquiredWith {
		mu.Lock()
		defer mu.Unlock()
		recorded := acquisitions
		acquisitions = nil
		return recorded
	}
	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, req *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			mu.Lock()
			acquisitions = append(acquisitions, acquiredWith{sessionKey: req.SessionKey, excluded: len(req.ExcludedNodes)})
			mu.Unlock()
			return &nmgen.AcquireMLNodeResponse{LockId: "lock", NodeId: fmt.Sprint("node-", len(req.ExcludedNodes)), Endpoint: mlNode.URL}, nil
		},
	})
	phase := new(chain.Phase)
	phase.SetEpoch(5)
	engine := NewEngine(ml, nil, nil, &memoryPayloads{}, fixedChainParams{}, phase, true, nil)

	keyed := recoveryRequest(t, devshard.RecoveryNone, 5)
	sessionKey := strings.Repeat("0a", 32)
	keyed.SessionKey = sessionKey
	_, err := engine.Execute(context.Background(), keyed)
	require.NoError(t, err)
	require.Equal(t, []acquiredWith{{sessionKey: sessionKey, excluded: 0}, {sessionKey: sessionKey, excluded: 1}}, taken())

	validator := &Validator{engine: engine}
	response, err := validator.executeMLRequest(context.Background(), "m", "e", []byte(`{}`))
	require.NoError(t, err)
	_ = response.Body.Close()
	require.Equal(t, []acquiredWith{{sessionKey: noSessionKey, excluded: 0}}, taken())

	unkeyed := recoveryRequest(t, devshard.RecoveryNone, 5)
	unkeyed.InferenceID = 2
	_, err = engine.Execute(context.Background(), unkeyed)
	require.NoError(t, err)
	require.Equal(t, []acquiredWith{{sessionKey: noSessionKey, excluded: 0}}, taken())
}

type encodingNodeManager struct {
	nmgen.NodeManagerClient
	acquiredKeys []string
}

func (m *encodingNodeManager) AcquireMLNode(_ context.Context, req *nmgen.AcquireMLNodeRequest, _ ...grpc.CallOption) (*nmgen.AcquireMLNodeResponse, error) {
	m.acquiredKeys = append(m.acquiredKeys, req.SessionKey)
	if _, err := proto.Marshal(req); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &nmgen.AcquireMLNodeResponse{LockId: "lock", NodeId: "node", Endpoint: "http://ml-node"}, nil
}

func (m *encodingNodeManager) ReleaseMLNode(context.Context, *nmgen.ReleaseMLNodeRequest, ...grpc.CallOption) (*nmgen.ReleaseMLNodeResponse, error) {
	return &nmgen.ReleaseMLNodeResponse{}, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Test flow:
//  1. On a fake clock, build an engine over a node manager client that encodes each Acquire as gRPC does, and an ML node that answers 200.
//  2. Execute with keys that are not 64 lowercase hex characters: a byte that is not UTF-8, a key over the length, an uppercase one and a plain word. Expect each to run on its first acquisition, which carries no key.
//  3. Execute with a well-formed key: expect its one acquisition to carry it.
func TestAMalformedSessionKeyIsDroppedBeforeTheAcquire(t *testing.T) {
	wellFormed := strings.Repeat("0a", 32)
	for name, sent := range map[string]struct{ key, acquired string }{
		"not UTF-8":   {key: "\xff", acquired: noSessionKey},
		"too long":    {key: wellFormed + "0", acquired: noSessionKey},
		"uppercase":   {key: strings.ToUpper(wellFormed), acquired: noSessionKey},
		"plain word":  {key: "session-digest", acquired: noSessionKey},
		"well formed": {key: wellFormed, acquired: wellFormed},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				nodeManager := &encodingNodeManager{}
				engine := newTestEngine(mlnodeclient.ClientForTest(nodeManager), nil, nil)
				engine.httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})}

				response, err := engine.executeMLRequest(t.Context(), "m", "e", sent.key, []byte(`{}`))
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				require.Equal(t, []string{sent.acquired}, nodeManager.acquiredKeys)
			})
		})
	}
}
