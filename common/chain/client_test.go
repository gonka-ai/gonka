package chain_test

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"common/chain"
)

func closedAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	return addr
}

func TestNew_DialSuccess(t *testing.T) {
	// grpc.Dial is non-blocking by default — succeeds even with no server
	c, err := chain.New("http://localhost:26657")
	require.NoError(t, err)
	assert.NotNil(t, c)
	assert.NotNil(t, c.InferenceQueryClient())
	assert.NotNil(t, c.BLSQueryClient())
	assert.NotNil(t, c.RestrictionsQueryClient())
	assert.NotNil(t, c.CometServiceClient())
}

func TestNew_ConnIsReturned(t *testing.T) {
	c, err := chain.New("localhost:9090")
	require.NoError(t, err)
	assert.NotNil(t, c.Conn())
}

func TestNewFromConn(t *testing.T) {
	c1, err := chain.New("localhost:9090")
	require.NoError(t, err)
	c2 := chain.NewFromConn(c1.Conn())
	assert.NotNil(t, c2)
}

func TestTLSEnabled_DefaultOff(t *testing.T) {
	t.Setenv(chain.EnvChainGRPCTLS, "")
	require.False(t, chain.TLSEnabled())
}

func TestTLSEnabled_Truthy(t *testing.T) {
	for _, v := range []string{"1", "true", "TRUE", "yes", " Yes "} {
		t.Run(v, func(t *testing.T) {
			t.Setenv(chain.EnvChainGRPCTLS, v)
			require.True(t, chain.TLSEnabled())
		})
	}
}

func TestNew_WithTLSEnvStillDials(t *testing.T) {
	t.Setenv(chain.EnvChainGRPCTLS, "true")
	c, err := chain.New("localhost:9090")
	require.NoError(t, err)
	assert.NotNil(t, c.Conn())
}

func TestRPCURLFromGRPCURL(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"host and port", "node:9090", "http://node:26657"},
		{"host only", "node", "http://node:26657"},
		{"ipv4", "10.0.0.4:9090", "http://10.0.0.4:26657"},
		{"ipv6", "[::1]:9090", "http://[::1]:26657"},
		{"scheme is dropped", "http://node:9090", "http://node:26657"},
		{"grpc resolver prefix", "dns:///node:9090", "http://node:26657"},
		{"surrounding space", "  node:9090  ", "http://node:26657"},
		{"empty", "", ""},
		{"no host", "://", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, chain.RPCURLFromGRPCURL(tc.in))
		})
	}
}

func TestResolveRPCURL(t *testing.T) {
	cases := []struct {
		name string
		grpc string
		rpc  string
		want string
	}{
		{"explicit wins over the gRPC host", "node:9090", "http://rpc:26657", "http://rpc:26657"},
		{"explicit is trimmed", "node:9090", "  http://rpc:26657  ", "http://rpc:26657"},
		{"empty derives from the gRPC host", "node:9090", "", "http://node:26657"},
		{"blank derives from the gRPC host", "node:9090", "   ", "http://node:26657"},
		{"empty derives from a resolver target", "dns:///node:9090", "", "http://node:26657"},
		{"no host gives empty", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, chain.ResolveRPCURL(tc.grpc, tc.rpc))
		})
	}
}

func TestNewWithRPCFallback_AcceptsDerivedRPCURL(t *testing.T) {
	rpcURL := chain.RPCURLFromGRPCURL("node:9090")
	c, err := chain.NewWithRPCFallback("node:9090", rpcURL)
	require.NoError(t, err)
	assert.NotNil(t, c.CometServiceClient())
}

func TestNewWithRPCFallback_RequiresRPCURL(t *testing.T) {
	_, err := chain.NewWithRPCFallback("node:9090", "")
	require.Error(t, err, "the explicit constructor must not silently skip the fallback")
}

func TestNewWithQueryFallback_DerivesMissingRPCURL(t *testing.T) {
	c, err := chain.NewWithQueryFallback("node:9090", "")
	require.NoError(t, err)
	assert.NotEqual(t, c.Conn(), c.QueryConn(), "queries must run on the fallback conn")
}

func TestNewWithQueryFallback_KeepsExplicitRPCURL(t *testing.T) {
	c, err := chain.NewWithQueryFallback("node:9090", "http://other:36657")
	require.NoError(t, err)
	assert.NotEqual(t, c.Conn(), c.QueryConn())
}

func TestNewWithQueryFallback_WithoutAnyRPCEndpointStaysOnGRPC(t *testing.T) {
	// A gRPC target with no host leaves nothing to derive from. Adding a
	// resilience feature must not stop a service from booting, so the client
	// runs on gRPC alone.
	c, err := chain.NewWithQueryFallback("://", "")
	require.NoError(t, err)
	assert.Equal(t, c.Conn(), c.QueryConn(), "queries must fall back to the direct conn")
}

// Test flow:
// 1. Dial a client with and without the RPC query fallback, then close it.
// 2. A call on the closed connection is refused with Canceled.
func TestClose_ReleasesTheConnectionTheClientDialed(t *testing.T) {
	addr := closedAddr(t)
	for name, dial := range map[string]func() (*chain.Client, error){
		"grpc only": func() (*chain.Client, error) { return chain.New(addr) },
		"with query fallback": func() (*chain.Client, error) {
			return chain.NewWithQueryFallback(addr, "http://"+addr)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := dial()
			require.NoError(t, err)

			require.NoError(t, c.Close())

			err = c.Conn().Invoke(context.Background(), "/test.Service/Method", nil, nil)
			assert.Equal(t, codes.Canceled, status.Code(err), "a closed client must refuse calls, got %v", err)
		})
	}
}

// Test flow:
// 1. Wrap a connection owned by another client with NewFromConn and close the wrapper.
// 2. A call on the owner's connection fails on its cancelled context, not on a closed connection.
func TestClose_LeavesAConnectionTheCallerOwnsAlone(t *testing.T) {
	owner, err := chain.New(closedAddr(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = owner.Close() })

	require.NoError(t, chain.NewFromConn(owner.Conn()).Close())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = owner.Conn().Invoke(ctx, "/test.Service/Method", nil, nil)
	assert.Equal(t, codes.Canceled, status.Code(err))
	assert.Contains(t, err.Error(), "context canceled", "the owner's connection must still be open, got %v", err)
}

// Test flow:
// 1. Close a nil client.
// 2. No error and no panic.
func TestClose_NilClientIsANoOp(t *testing.T) {
	var c *chain.Client
	require.NoError(t, c.Close())
}
