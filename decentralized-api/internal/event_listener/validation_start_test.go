package event_listener

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decentralized-api/chainphase"
	"decentralized-api/cosmosclient"
	"decentralized-api/internal"

	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const validationStartDeadline = 5 * time.Second

type startedValidation struct {
	stageHeight int64
	blockHash   string
}

type recordingValidator struct {
	MockOffChainValidator
	started chan startedValidation
}

func (v *recordingValidator) ValidateAll(stageHeight int64, blockHash string) {
	v.started <- startedValidation{stageHeight: stageHeight, blockHash: blockHash}
}

type epochGroupQueryClient struct {
	types.QueryClient
}

func (epochGroupQueryClient) EpochGroupData(context.Context, *types.QueryGetEpochGroupDataRequest, ...grpc.CallOption) (*types.QueryGetEpochGroupDataResponse, error) {
	return &types.QueryGetEpochGroupDataResponse{EpochGroupData: types.EpochGroupData{
		ValidationWeights: []*types.ValidationWeight{{MemberAddress: integrationTestSeedParticipant, Weight: 1}},
	}}, nil
}

func activeParticipantCache() *internal.EpochGroupDataCache {
	recorder := &cosmosclient.MockCosmosMessageClient{}
	recorder.On("NewInferenceQueryClient").Return(epochGroupQueryClient{})
	return internal.NewEpochGroupDataCache(recorder)
}

func requireStartedValidation(t *testing.T, validator *recordingValidator, want startedValidation) {
	t.Helper()
	select {
	case got := <-validator.started:
		require.Equal(t, want, got)
	case <-time.After(validationStartDeadline):
		t.Fatalf("validation of stage %d did not start", want.stageHeight)
	}
}

func validationStartSetup(t *testing.T) (*IntegrationTestSetup, *recordingValidator, types.EpochContext) {
	t.Helper()
	setup := createIntegrationTestSetup(nil, nil)
	validator := &recordingValidator{started: make(chan startedValidation, 10)}
	setup.Dispatcher.offChainValidator = validator

	epoch := types.Epoch{Index: 1, PocStartBlockHeight: 100}
	setup.setLatestEpoch(epoch.PocStartBlockHeight, epoch)
	require.NoError(t, setup.simulateBlock(epoch.PocStartBlockHeight+1))
	return setup, validator, types.NewEpochContext(epoch, *setup.EpochParams)
}

// Test flow:
//  1. The block that opens the validation window is dropped (the status read fails, so the block is not processed).
//  2. The next block of the window is processed.
//  3. Validation of the stage starts on that later block, with the opening block's hash.
func TestValidationStartsOnTheNextBlockWhenTheOpeningBlockIsNotProcessed(t *testing.T) {
	setup, validator, epoch := validationStartSetup(t)
	syncedStatus := setup.Dispatcher.getStatusFunc
	setup.Dispatcher.getStatusFunc = func() (*coretypes.ResultStatus, error) {
		return nil, errors.New("connection refused")
	}
	require.Error(t, setup.simulateBlock(epoch.StartOfPoCValidation()))
	setup.Dispatcher.getStatusFunc = syncedStatus

	require.NoError(t, setup.simulateBlock(epoch.StartOfPoCValidation()+1))

	requireStartedValidation(t, validator, startedValidation{stageHeight: 100, blockHash: "block-hash-100"})
}

// Test flow:
//  1. A confirmation PoC event is active, and the block that opens its validation window is dropped.
//  2. The next block of the window is dispatched.
//  3. Confirmation validation of the stage starts on that later block, with the seed block hash.
func TestConfirmationValidationStartsOnTheNextBlockWhenTheOpeningBlockIsNotProcessed(t *testing.T) {
	const triggerHeight = 150
	setup, validator, _ := validationStartSetup(t)
	event := &types.ConfirmationPoCEvent{TriggerHeight: triggerHeight, GenerationStartHeight: triggerHeight + 2, PocSeedBlockHash: "seed-hash"}
	dispatch := func(blockHeight int64) {
		setup.PhaseTracker.Update(
			chainphase.BlockInfo{Height: blockHeight, Hash: "hash"},
			&types.Epoch{Index: 1, PocStartBlockHeight: 100}, setup.EpochParams, true, event)
		setup.Dispatcher.handlePhaseTransitions(t.Context(), *setup.PhaseTracker.GetCurrentEpochState())
	}
	setup.Dispatcher.epochGroupDataCache = activeParticipantCache()

	dispatch(event.GetValidationStart(setup.EpochParams) - 1)
	dispatch(event.GetValidationStart(setup.EpochParams) + 1)

	requireStartedValidation(t, validator, startedValidation{stageHeight: triggerHeight, blockHash: "seed-hash"})
}

// Test flow:
//  1. For each sequence of processed block heights, the process's first processed height is recorded and claim is called in order on a fresh validationStarts.
//  2. The claim results are compared against the expected start decision for every block, covering the opening block, a missed opening block, the last block of the window, a wholly missed window, a restart inside the window, and a process that ran before the window but only learned about the stage inside it.
func TestValidationStartsClaim(t *testing.T) {
	const (
		stage       = int64(100)
		windowStart = int64(124)
		windowEnd   = int64(133)
	)
	cases := []struct {
		name           string
		firstProcessed int64
		blocks         []int64
		want           []bool
	}{
		{"opening block starts once", 123, []int64{123, 124, 125}, []bool{false, true, false}},
		{"opening block after a restart", 124, []int64{124, 125}, []bool{true, false}},
		{"opening block missed", 123, []int64{123, 126, 127}, []bool{false, true, false}},
		{"last block of the window", 123, []int64{123, 133}, []bool{false, true}},
		{"whole window missed", 123, []int64{123, 134}, []bool{false, false}},
		{"restart inside the window", 126, []int64{126, 127}, []bool{false, false}},
		{"running before the window, stage learned late", 120, []int64{126, 127}, []bool{true, false}},
		{"earlier block processed late", 124, []int64{124, 123, 125}, []bool{true, false, false}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var starts validationStarts
			starts.recordProcessedBlock(testCase.firstProcessed)
			for i, blockHeight := range testCase.blocks {
				require.Equal(t, testCase.want[i], starts.claim(stage, blockHeight, windowStart, windowEnd), "block %d", blockHeight)
			}
		})
	}
}

// Test flow:
//  1. A stage is claimed on its opening block, then released after a failed start.
//  2. A later block of the same window reclaims the stage once.
//  3. A further block does not start it again.
func TestValidationStartsReleaseAllowsAnotherStart(t *testing.T) {
	var starts validationStarts
	require.True(t, starts.claim(100, 124, 124, 133))

	starts.release(100)

	require.True(t, starts.claim(100, 125, 124, 133))
	require.False(t, starts.claim(100, 126, 124, 133))
}

// Test flow:
//  1. A stage starts on its opening block, then a newer stage's opening block is seen before the window and is awaited.
//  2. The first stage's start fails and is released.
//  3. Release does not clobber the newer stage's await, so the newer stage still starts on a later block of its own window.
func TestValidationStartsReleaseKeepsANewerAwaitedStage(t *testing.T) {
	var starts validationStarts
	require.True(t, starts.claim(100, 124, 124, 133))
	require.False(t, starts.claim(150, 149, 150, 159))

	starts.release(100)

	require.True(t, starts.claim(150, 151, 150, 159))
}

// Test flow:
//  1. A stage's opening block is awaited, then many workers call claim for the opening block at once.
//  2. Exactly one worker is told to start validation; the rest are refused.
func TestValidationStartsClaimStartsOnceUnderConcurrentWorkers(t *testing.T) {
	const (
		stage       = int64(100)
		windowStart = int64(124)
		windowEnd   = int64(133)
	)
	var starts validationStarts
	require.False(t, starts.claim(stage, windowStart-1, windowStart, windowEnd))

	const workers = 50
	var wg sync.WaitGroup
	var started int64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if starts.claim(stage, windowStart, windowStart, windowEnd) {
				atomic.AddInt64(&started, 1)
			}
		}()
	}
	wg.Wait()

	require.Equal(t, int64(1), started)
}

// Test flow:
//  1. A PoC stage and a confirmation stage, at different heights, share one validationStarts.
//  2. Each starts once on its own opening block, independently of the other, and neither starts a second time.
func TestValidationStartsClaimHandlesPoCAndConfirmationOnOneInstance(t *testing.T) {
	var starts validationStarts
	starts.recordProcessedBlock(124)

	require.True(t, starts.claim(100, 124, 124, 133))
	require.True(t, starts.claim(150, 160, 160, 169))

	require.False(t, starts.claim(100, 125, 124, 133))
	require.False(t, starts.claim(150, 161, 160, 169))
}

type blockingBlockHashReader struct{ release chan struct{} }

func (b blockingBlockHashReader) GetBlockHash(int64) (string, error) {
	<-b.release
	return "late", nil
}

type fixedBlockHashReader struct {
	hash string
	err  error
}

func (f fixedBlockHashReader) GetBlockHash(int64) (string, error) { return f.hash, f.err }

// Test flow:
//  1. A reader whose GetBlockHash never answers is read with a short timeout.
//  2. getBlockHashWithTimeout returns an error instead of blocking, so the caller can release the stage.
func TestGetBlockHashWithTimeoutReportsAHungRead(t *testing.T) {
	reader := blockingBlockHashReader{release: make(chan struct{})}
	defer close(reader.release)

	_, err := getBlockHashWithTimeout(reader, 100, 20*time.Millisecond)

	require.Error(t, err)
}

// Test flow:
//  1. A reader that answers immediately is read within the timeout.
//  2. getBlockHashWithTimeout returns the reader's hash and no error.
func TestGetBlockHashWithTimeoutReturnsTheHash(t *testing.T) {
	hash, err := getBlockHashWithTimeout(fixedBlockHashReader{hash: "hash-100"}, 100, time.Second)

	require.NoError(t, err)
	require.Equal(t, "hash-100", hash)
}

// Test flow:
//  1. A dispatcher processes its first block already inside the validation window, as a process that restarted or caught up there would.
//  2. The opening block was never seen, so validation does not start: an earlier instance may still be running the jobs it dispatched.
func TestValidationDoesNotStartWhenTheFirstProcessedBlockIsInsideTheWindow(t *testing.T) {
	setup := createIntegrationTestSetup(nil, nil)
	validator := &recordingValidator{started: make(chan startedValidation, 10)}
	setup.Dispatcher.offChainValidator = validator

	epoch := types.Epoch{Index: 1, PocStartBlockHeight: 100}
	setup.setLatestEpoch(epoch.PocStartBlockHeight, epoch)
	epochContext := types.NewEpochContext(epoch, *setup.EpochParams)

	require.NoError(t, setup.simulateBlock(epochContext.StartOfPoCValidation()+2))

	select {
	case got := <-validator.started:
		t.Fatalf("validation started after a restart inside the window: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}
}
