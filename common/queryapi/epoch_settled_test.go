package queryapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	tmversion "github.com/cometbft/cometbft/proto/tendermint/version"
	cmtversion "github.com/cometbft/cometbft/version"
	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	"github.com/golang/protobuf/proto"
	"github.com/labstack/echo/v4"
	blstypes "github.com/productscience/inference/x/bls/types"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	restrictionstypes "github.com/productscience/inference/x/restrictions/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"common/chain"
)

// These tests cover how long a numbered epoch's answer is kept. They are in
// this package, not in tests/, because they move the clock of the handlers'
// shared reads.

// settledInference answers the two inference queries the epoch load makes.
type settledInference struct {
	chain.InferenceClient

	current       atomic.Uint64
	currentFails  atomic.Bool
	excludedFails atomic.Bool
	// afterExcluded runs once the excluded list has been read, which is the
	// last read of an epoch's data.
	afterExcluded func()
}

func (f *settledInference) GetCurrentEpoch(context.Context, *inferencetypes.QueryGetCurrentEpochRequest, ...grpc.CallOption) (*inferencetypes.QueryGetCurrentEpochResponse, error) {
	if f.currentFails.Load() {
		return nil, errors.New("current epoch unavailable")
	}
	return &inferencetypes.QueryGetCurrentEpochResponse{Epoch: f.current.Load()}, nil
}

func (f *settledInference) ExcludedParticipants(context.Context, *inferencetypes.QueryExcludedParticipantsRequest, ...grpc.CallOption) (*inferencetypes.QueryExcludedParticipantsResponse, error) {
	if f.excludedFails.Load() {
		return nil, errors.New("excluded participants unavailable")
	}
	if f.afterExcluded != nil {
		defer f.afterExcluded()
	}
	return &inferencetypes.QueryExcludedParticipantsResponse{}, nil
}

// settledComet answers the store, block and validator queries, and counts
// loads by their proof query.
type settledComet struct {
	cmtservice.ServiceClient

	value      []byte
	loads      atomic.Int64
	blockFails atomic.Bool
	noProof    atomic.Bool
}

func (f *settledComet) ABCIQuery(_ context.Context, req *cmtservice.ABCIQueryRequest, _ ...grpc.CallOption) (*cmtservice.ABCIQueryResponse, error) {
	if !req.Prove {
		return &cmtservice.ABCIQueryResponse{Value: f.value}, nil
	}
	f.loads.Add(1)
	if f.noProof.Load() {
		return &cmtservice.ABCIQueryResponse{Value: f.value, Height: 100}, nil
	}
	return &cmtservice.ABCIQueryResponse{
		Value:    f.value,
		ProofOps: &cmtservice.ProofOps{Ops: []cmtservice.ProofOp{{Type: "iavl:v", Key: []byte("key"), Data: []byte("value")}}},
		Height:   100,
	}, nil
}

func (f *settledComet) GetBlockByHeight(_ context.Context, req *cmtservice.GetBlockByHeightRequest, _ ...grpc.CallOption) (*cmtservice.GetBlockByHeightResponse, error) {
	if f.blockFails.Load() {
		return nil, errors.New("block unavailable")
	}
	return &cmtservice.GetBlockByHeightResponse{
		Block: &tmproto.Block{
			Header: tmproto.Header{
				Version:         tmversion.Consensus{Block: cmtversion.BlockProtocol},
				Height:          req.Height,
				ChainID:         "gonka-test",
				AppHash:         []byte("apphash"),
				ProposerAddress: bytes.Repeat([]byte{0xAB}, 20),
			},
		},
		SdkBlock: &cmtservice.Block{
			Header: cmtservice.Header{Height: req.Height, ChainID: "gonka-test", AppHash: []byte("apphash")},
		},
	}, nil
}

func (f *settledComet) GetValidatorSetByHeight(context.Context, *cmtservice.GetValidatorSetByHeightRequest, ...grpc.CallOption) (*cmtservice.GetValidatorSetByHeightResponse, error) {
	return &cmtservice.GetValidatorSetByHeightResponse{}, nil
}

type settledChain struct {
	inference *settledInference
	comet     *settledComet
}

func (c *settledChain) InferenceQueryClient() chain.InferenceClient            { return c.inference }
func (c *settledChain) BLSQueryClient() blstypes.QueryClient                   { return nil }
func (c *settledChain) RestrictionsQueryClient() restrictionstypes.QueryClient { return nil }
func (c *settledChain) CometServiceClient() cmtservice.ServiceClient           { return c.comet }

// settledHandlers returns handlers on a fake chain whose current epoch is 10,
// with the clock of the numbered-epoch reads in the test's hands.
func settledHandlers(t *testing.T) (*Handlers, *settledChain, *testClock) {
	t.Helper()
	value, err := proto.Marshal(&inferencetypes.ActiveParticipants{CreatedAtBlockHeight: 100, EpochGroupId: 1})
	require.NoError(t, err)

	c := &settledChain{inference: &settledInference{}, comet: &settledComet{value: value}}
	c.inference.current.Store(10)

	h := NewHandlers(c)
	clock := &testClock{t: time.Unix(1_700_000_000, 0)}
	h.epochParticipants.now = clock.now
	h.currentEpochParticipants.now = clock.now
	h.currentEpochNumber.now = clock.now
	return h, c, clock
}

func requestEpoch(t *testing.T, h *Handlers, epoch string) {
	t.Helper()
	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/v1/epochs/"+epoch+"/participants", nil), rec)
	require.NoError(t, h.GetEpochParticipants(c, epoch))
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestEpochParticipants_PastEpochIsKeptForAnHour(t *testing.T) {
	h, c, clock := settledHandlers(t)

	requestEpoch(t, h, "7")
	require.Equal(t, int64(1), c.comet.loads.Load())

	clock.advance(59 * time.Minute)
	requestEpoch(t, h, "7")
	require.Equal(t, int64(1), c.comet.loads.Load(), "a past epoch is not loaded again inside the hour")

	clock.advance(2 * time.Minute)
	requestEpoch(t, h, "7")
	require.Equal(t, int64(2), c.comet.loads.Load(), "after the hour it is loaded once more")
}

func TestEpochParticipants_CurrentAndUpcomingByNumberAreKeptForOneBlock(t *testing.T) {
	for _, epoch := range []string{"10", "11"} {
		t.Run(epoch, func(t *testing.T) {
			h, c, clock := settledHandlers(t)

			requestEpoch(t, h, epoch)
			requestEpoch(t, h, epoch)
			require.Equal(t, int64(1), c.comet.loads.Load())

			clock.advance(7 * time.Second)
			requestEpoch(t, h, epoch)
			require.Equal(t, int64(2), c.comet.loads.Load(), "its exclusions can still change, so it is loaded again")
		})
	}
}

var incompleteCases = map[string]func(c *settledChain, fails bool){
	"excluded list missing": func(c *settledChain, fails bool) { c.inference.excludedFails.Store(fails) },
	"block missing":         func(c *settledChain, fails bool) { c.comet.blockFails.Store(fails) },
	"proof missing":         func(c *settledChain, fails bool) { c.comet.noProof.Store(fails) },
}

func TestEpochParticipants_AnIncompletePastAnswerIsKeptForASecond(t *testing.T) {
	for name, setFails := range incompleteCases {
		t.Run(name, func(t *testing.T) {
			h, c, clock := settledHandlers(t)

			setFails(c, true)
			requestEpoch(t, h, "7") // still answered, as before
			requestEpoch(t, h, "7")
			require.Equal(t, int64(1), c.comet.loads.Load(), "callers that arrive together share it")

			setFails(c, false)
			clock.advance(2 * time.Second)
			requestEpoch(t, h, "7")
			require.Equal(t, int64(2), c.comet.loads.Load(), "the missing part is asked for again after a second")

			clock.advance(30 * time.Minute)
			requestEpoch(t, h, "7")
			require.Equal(t, int64(2), c.comet.loads.Load(), "the complete answer is kept")
		})
	}
}

func TestEpochParticipants_AnIncompleteCurrentAnswerIsKeptForASecond(t *testing.T) {
	for name, setFails := range incompleteCases {
		t.Run(name, func(t *testing.T) {
			h, c, clock := settledHandlers(t)

			setFails(c, true)
			requestEpoch(t, h, "current")
			setFails(c, false)
			clock.advance(2 * time.Second)
			requestEpoch(t, h, "current")
			require.Equal(t, int64(2), c.comet.loads.Load(), "the missing part is asked for again after a second")

			clock.advance(2 * time.Second)
			requestEpoch(t, h, "current")
			require.Equal(t, int64(2), c.comet.loads.Load(), "the complete answer is kept for a block")

			clock.advance(5 * time.Second)
			requestEpoch(t, h, "current")
			require.Equal(t, int64(3), c.comet.loads.Load())
		})
	}
}

// The epoch ends while its answer is being loaded: the current epoch moves on
// right after the epoch's data was read. That data was read while the epoch
// was current, so an exclusion from its last block may be missing, and the
// answer must not be kept as settled.
func TestEpochParticipants_AnEpochThatEndsDuringItsLoadIsNotKeptLong(t *testing.T) {
	h, c, clock := settledHandlers(t)
	c.inference.afterExcluded = func() { c.inference.current.Store(11) }

	requestEpoch(t, h, "10")
	require.Equal(t, int64(1), c.comet.loads.Load())

	clock.advance(7 * time.Second)
	requestEpoch(t, h, "10")
	require.Equal(t, int64(2), c.comet.loads.Load(), "the first answer was kept for one block, not an hour")

	// The second load began with epoch 10 already past, so that one is kept.
	clock.advance(30 * time.Minute)
	requestEpoch(t, h, "10")
	require.Equal(t, int64(2), c.comet.loads.Load())
}

func TestEpochParticipants_WithoutTheCurrentEpochNothingIsKeptLong(t *testing.T) {
	h, c, clock := settledHandlers(t)
	c.inference.currentFails.Store(true)

	requestEpoch(t, h, "7")
	clock.advance(7 * time.Second)
	requestEpoch(t, h, "7")
	require.Equal(t, int64(2), c.comet.loads.Load())
}

func TestEpochParticipants_AnEpochIsKeptLongOnceItIsPast(t *testing.T) {
	h, c, clock := settledHandlers(t)

	requestEpoch(t, h, "10") // the current epoch
	clock.advance(7 * time.Second)

	c.inference.current.Store(11) // the chain moves on
	requestEpoch(t, h, "10")
	require.Equal(t, int64(2), c.comet.loads.Load())

	clock.advance(30 * time.Minute)
	requestEpoch(t, h, "10")
	require.Equal(t, int64(2), c.comet.loads.Load(), "epoch 10 is past now and kept")
}
