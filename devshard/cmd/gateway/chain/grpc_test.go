package chain

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	commonchain "common/chain"
	errorsmod "cosmossdk.io/errors"
	authztypes "github.com/cosmos/cosmos-sdk/x/authz"
	gogoany "github.com/cosmos/gogoproto/types/any"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Test flow:
//  1. Create a GRPCChain configured with a padded chain id and no gRPC connection.
//  2. Call ChainID.
//  3. Assert it returns the configured id trimmed, without asking the node.
func TestAConfiguredChainIDIsUsedWithoutAskingTheNode(t *testing.T) {
	grpcChain := NewGRPCChain(nil, "  gonka-mainnet  ")

	chainID, err := grpcChain.ChainID(context.Background())
	if err != nil {
		t.Fatalf("ChainID: %v", err)
	}
	if chainID != "gonka-mainnet" {
		t.Fatalf("chain id = %q, want the configured one", chainID)
	}
}

// Test flow:
//  1. For each table case's governance model_args (the flag and value as separate args, joined by '=', absent, valueless, non-numeric, overflowing, and repeated), call `maxModelLenOf`.
//  2. Assert it returns the flag's value, or 0 whenever the args carry no plain number for it.
func TestMaxModelLenIsReadFromTheModelsVLLMArguments(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string
		want uint64
	}{
		{name: "flag_and_value_as_separate_args", args: []string{"--tensor-parallel-size", "8", "--max-model-len", "180000"}, want: 180000},
		{name: "flag_joined_to_its_value", args: []string{"--max-model-len=400000", "--enable-auto-tool-choice"}, want: 400000},
		{name: "flag_absent", args: []string{"--tensor-parallel-size", "8"}},
		{name: "flag_without_a_value", args: []string{"--max-model-len"}},
		{name: "flag_followed_by_another_flag", args: []string{"--max-model-len", "--enable-auto-tool-choice"}},
		{name: "non_numeric_value", args: []string{"--max-model-len", "auto"}},
		{name: "overflowing_value", args: []string{"--max-model-len=99999999999999999999999"}},
		{name: "a_longer_flag_sharing_the_prefix", args: []string{"--max-model-len-override", "5"}},
		{name: "no_args"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := maxModelLenOf(testCase.args); got != testCase.want {
				t.Fatalf("maxModelLenOf(%q) = %d, want %d", testCase.args, got, testCase.want)
			}
		})
	}
}

// grantDouble is a grpc.ClientConnInterface that answers exactly one RPC -- authz's Grants -- and fails any other, so a test can prove which question the gateway asked the chain and with which fields. It dials nothing and spawns nothing.
type grantDouble struct {
	mu       sync.Mutex
	methods  []string
	requests []*authztypes.QueryGrantsRequest
	grants   []*authztypes.Grant
	err      error
}

func (d *grantDouble) Invoke(_ context.Context, method string, args, reply any, _ ...grpc.CallOption) error {
	d.mu.Lock()
	d.methods = append(d.methods, method)
	d.mu.Unlock()
	if method != "/cosmos.authz.v1beta1.Query/Grants" {
		return status.Error(codes.Unimplemented, "the gateway asked something other than the chain's own Grants query: "+method)
	}
	if d.err != nil {
		return d.err
	}
	request, ok := args.(*authztypes.QueryGrantsRequest)
	if !ok {
		return status.Errorf(codes.Internal, "Grants args are %T, want *QueryGrantsRequest", args)
	}
	d.mu.Lock()
	d.requests = append(d.requests, request)
	grants := d.grants
	d.mu.Unlock()
	response, ok := reply.(*authztypes.QueryGrantsResponse)
	if !ok {
		return status.Errorf(codes.Internal, "Grants reply is %T, want *QueryGrantsResponse", reply)
	}
	*response = authztypes.QueryGrantsResponse{Grants: grants}
	return nil
}

// NewStream fails every stream: the warm key grant check is a unary query, so a stream would mean the gateway went somewhere else entirely.
func (d *grantDouble) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Error(codes.Unimplemented, "the warm key grant check is a unary query, never a stream")
}

func (d *grantDouble) recorded() ([]string, []*authztypes.QueryGrantsRequest) {
	d.mu.Lock()
	defer d.mu.Unlock()
	methods := make([]string, len(d.methods))
	copy(methods, d.methods)
	requests := make([]*authztypes.QueryGrantsRequest, len(d.requests))
	copy(requests, d.requests)
	return methods, requests
}

// Test flow:
//  1. Build a GRPCChain over a connection double that answers only authz's Grants, with one grant whose expiration has passed -- the kind inference's GranteesByMessageType would filter out (it skips expired grants and grantees with no account) but the chain's own Grants query, which HasWarmKeyGrant reads, still returns.
//  2. Call WarmKeyGranted, then empty the double's grants and call it again.
//  3. Assert the first call reports true -- a grant the old GranteesByMessageType reading would have hidden is one the chain still accepts -- and the second reports false once the chain returns nothing.
//  4. Assert both calls went to exactly the Grants RPC with the (granter, grantee, warm-key marker) triple the chain's HasWarmKeyGrant itself queries, and that no other RPC was asked.
func TestWarmKeyGrantedAsksTheChainItsOwnGrantsQuestion(t *testing.T) {
	expired := time.Now().Add(-time.Hour)
	double := &grantDouble{grants: []*authztypes.Grant{{
		Authorization: &gogoany.Any{TypeUrl: inferencetypes.WarmKeyGrantMarkerTypeURL},
		Expiration:    &expired, // Expired grants are what GranteesByMessageType hides and authz Grants still returns.
	}}}
	grpcChain := NewGRPCChain(commonchain.NewFromConn(double), "test-chain")

	granted, err := grpcChain.WarmKeyGranted(context.Background(), "gonka1owner", "gonka1warm")
	if err != nil {
		t.Fatalf("WarmKeyGranted: %v", err)
	}
	if !granted {
		t.Fatal("WarmKeyGranted = false, want true: the chain's Grants returned a grant the old reading would have hidden")
	}

	double.mu.Lock()
	double.grants = nil
	double.mu.Unlock()
	granted, err = grpcChain.WarmKeyGranted(context.Background(), "gonka1owner", "gonka1warm")
	if err != nil {
		t.Fatalf("WarmKeyGranted with no grants: %v", err)
	}
	if granted {
		t.Fatal("WarmKeyGranted = true, want false: the chain's Grants returned nothing")
	}

	methods, requests := double.recorded()
	if len(methods) != 2 {
		t.Fatalf("asked %d RPCs, want 2 (one per WarmKeyGranted call), all to authz Grants: %v", len(methods), methods)
	}
	for i, method := range methods {
		if method != "/cosmos.authz.v1beta1.Query/Grants" {
			t.Fatalf("RPC %d was %s, want the chain's own Grants query: the pre-check must ask the chain's question, not a stricter reading of it", i, method)
		}
	}
	for i, request := range requests {
		if request.Granter != "gonka1owner" || request.Grantee != "gonka1warm" {
			t.Errorf("grant query %d = (%q, %q), want (gonka1owner, gonka1warm)", i, request.Granter, request.Grantee)
		}
		if request.MsgTypeUrl != inferencetypes.WarmKeyGrantMarkerTypeURL {
			t.Errorf("grant query %d msg type = %q, want the warm-key marker %q", i, request.MsgTypeUrl, inferencetypes.WarmKeyGrantMarkerTypeURL)
		}
	}
}

func noGrantErr() error {
	return errorsmod.Wrapf(authztypes.ErrNoAuthorizationFound, "authorization not found for %s type", inferencetypes.WarmKeyGrantMarkerTypeURL)
}

// Test flow:
//  1. For each form the grant query's answer can arrive in -- the chain's own not-found as the node's gRPC server sends it, that same error once a transport has wrapped it, a NotFound carrying the authz text, an Unavailable, an Unknown with other text, and a NotFound without the text -- call WarmKeyGranted over a double answering that form.
//  2. Assert the no-grant forms report false without an error and every other form returns an error, so the screen fails open on anything that is not the chain's own answer.
func TestWarmKeyGrantedTreatsOnlyTheChainItsOwnNoGrantAsNoGrant(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		wantNoGrant bool
	}{
		{name: "the chain's own not-found over direct gRPC", err: status.Convert(noGrantErr()).Err(), wantNoGrant: true},
		{name: "the chain's own not-found once a transport wrapped it", err: fmt.Errorf("query conn: %w", status.Convert(noGrantErr()).Err()), wantNoGrant: true},
		{name: "a NotFound carrying the authz text", err: status.Error(codes.NotFound, noGrantErr().Error()), wantNoGrant: true},
		{name: "unavailable", err: status.Error(codes.Unavailable, "chain gRPC is down")},
		{name: "unknown with other text", err: status.Error(codes.Unknown, nodeFailureLog)},
		{name: "not found without the text", err: status.Error(codes.NotFound, "grant store empty")},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			grpcChain := NewGRPCChain(commonchain.NewFromConn(&grantDouble{err: testCase.err}), "test-chain")

			granted, err := grpcChain.WarmKeyGranted(context.Background(), "gonka1owner", "gonka1warm")

			if testCase.wantNoGrant {
				if err != nil {
					t.Fatalf("WarmKeyGranted error = %v, want the chain's no-grant answer without an error", err)
				}
				if granted {
					t.Fatal("WarmKeyGranted = true, want the chain's no-grant answer to read as false")
				}
				return
			}
			if err == nil {
				t.Fatal("WarmKeyGranted error = nil, want a failure to stay a failure instead of reading as no grant")
			}
			if granted {
				t.Fatal("WarmKeyGranted = true, want false alongside the error")
			}
		})
	}
}
