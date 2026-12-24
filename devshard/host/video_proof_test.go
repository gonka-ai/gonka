package host

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/internal/testutil"
	"devshard/types"
)

const videoJob = `{"fps":24,"height":720,"max_tokens":100,"model":"llama","prompt":"a cat","seconds":5,"width":1280}`

type heldEngine struct {
	devshard.InferenceEngine
	release chan struct{}
	jobs    []devshard.ExecuteRequest
}

func (e *heldEngine) Execute(ctx context.Context, job devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	e.jobs = append(e.jobs, job)
	<-e.release
	return e.InferenceEngine.Execute(ctx, job)
}

// Test flow:
//  1. Give a restarted executor and another member the diffs of a confirmed inference, have each resume a saved prompt, and hold the run.
//  2. Assert the executor runs it once, from storage first, and proves a video's prompt at once and a text's never. The other member runs and proves nothing.
//  3. Let the run end, and assert the executor has the finish and proves nothing any more.
func TestARestartedExecutorResumesAndProvesItsVideo(t *testing.T) {
	for name, testCase := range map[string]struct {
		slot          int
		prompt, proof []byte
	}{
		"a video":        {storedFinishExecutor, []byte(videoJob), []byte(videoJob)},
		"a text":         {storedFinishExecutor, testutil.TestPrompt, nil},
		"another member": {(storedFinishExecutor + 1) % 3, []byte(videoJob), nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				escrow := newStoredFinishEscrow(t)
				h := escrow.openHost(t, testCase.slot, escrow.start, escrow.confirm)
				engine := &heldEngine{InferenceEngine: escrow.engine, release: make(chan struct{})}
				h.engine = engine

				h.ResumeVideo(context.Background(), storedFinishInference, testCase.prompt)
				require.Equal(t, testCase.proof, h.VideoRequest(storedFinishInference))
				close(engine.release)
				synctest.Wait()

				require.Nil(t, h.VideoRequest(storedFinishInference))
				if testCase.slot != storedFinishExecutor {
					require.Empty(t, engine.jobs)
					return
				}
				require.Len(t, engine.jobs, 1)
				require.Equal(t, devshard.RecoveryStoredFirst, engine.jobs[0].Recovery)
				require.Equal(t, testCase.prompt, engine.jobs[0].Prompt)
				requireStoredFinish(t, h, escrow.engine.answer)
			})
		})
	}
}

type provingExecutor struct {
	answeringExecutor
	proof []byte
	err   error
}

func (e provingExecutor) ChallengeReceipt(context.Context, uint64, *InferencePayload, []types.Diff) ([]byte, []*types.DevshardTx, []byte, error) {
	return nil, nil, e.proof, e.err
}

// Test flow:
//  1. Ask a member past the execution timeout, against executors that send different proofs.
//  2. Assert it rejects the timeout only for the prompt the record committed to and only when it is a video's.
func TestAVoterRejectsOnlyTheProofOfTheCommittedVideo(t *testing.T) {
	video, text := []byte(videoJob), testutil.TestPrompt
	other := []byte(`{"model":"llama","prompt":"a dog","max_tokens":100}`)
	for name, testCase := range map[string]struct {
		committed, proof []byte
		err              error
		isAccepted       bool
	}{
		"the committed video": {committed: video, proof: video},
		"another video":       {committed: video, proof: other, isAccepted: true},
		"a committed text":    {committed: text, proof: text, isAccepted: true},
		"no proof":            {committed: video, isAccepted: true},
		"no answer":           {committed: video, err: errors.New("down"), isAccepted: true},
	} {
		t.Run(name, func(t *testing.T) {
			escrow := newStoredFinishEscrow(t)
			voter := escrow.openHost(t, (storedFinishExecutor+1)%3, escrow.start, escrow.confirm)
			st, rec, _ := voter.SnapshotForTimeout(storedFinishInference)
			canonical, err := devshard.CanonicalizeJSON(testCase.committed)
			require.NoError(t, err)
			rec.PromptHash, err = devshard.CanonicalPromptHash(canonical)
			require.NoError(t, err)
			executor := provingExecutor{proof: testCase.proof, err: testCase.err}

			isAccepted, err := VerifyExecutionTimeout(context.Background(), st, storedFinishInference, rec, nil, executor, voter, voter, st.Config, rec.ConfirmedAt+st.Config.ExecutionTimeout)

			require.NoError(t, err)
			require.Equal(t, testCase.isAccepted, isAccepted)
		})
	}
}
