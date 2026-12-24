package inference

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"common/completionapi"
	"devshard/host"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

const refusalStream = "data: " + nodeRefusal + "\n\ndata: [DONE]\n\n"

type acceptedFinishSignature struct{}

func (acceptedFinishSignature) VerifyFinishProposerSig(*types.MsgFinishInference) error { return nil }

// verifyMiss asks another host whether payload proves that the executor's finish is an error miss.
func verifyMiss(t *testing.T, executed executedPrompt, payload []byte) (isMiss bool, rejectCause string) {
	t.Helper()
	finish := &types.MsgFinishInference{
		InferenceId:  1,
		EscrowId:     "e",
		ResponseHash: executed.result.ResponseHash,
		ServedHash:   executed.result.ServedHash,
	}
	state := types.EscrowState{
		EscrowID:   "e",
		Inferences: map[uint64]*types.InferenceRecord{1: {Status: types.StatusFinished, ResponseHash: finish.ResponseHash}},
	}
	mempool := []*types.DevshardTx{{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}}}
	isMiss, _, rejectCause, err := host.VerifyErrorMiss(state, 1, nil, payload, mempool, acceptedFinishSignature{})
	require.NoError(t, err)
	return isMiss, rejectCause
}

// receivedEnvelope is the stream as the gateway would offer it for proof.
func receivedEnvelope(t *testing.T, forwarded string) []byte {
	t.Helper()
	envelope, err := json.Marshal(completionapi.SerializedStreamedResponse{Events: dataLines(forwarded)})
	require.NoError(t, err)
	return envelope
}

// Test flow:
//  1. Execute a request the ML node refuses in a 200 event stream or with a plain 400.
//  2. Assert each form ends in the zero-cost finish of the plain 400, over the same stored bytes.
//  3. Offer the stored bytes, and the stream the gateway received, as proof of an error miss.
//  4. Assert the verifier rejects both.
func TestARefusalNeverProvesAMiss(t *testing.T) {
	plainRefusal := func() *http.Response { return nodeAnswer(http.StatusBadRequest, "application/json", nodeRefusal) }
	plain := executePrompt(t, promptWithPart(inlineImage), 0, plainRefusal)
	for name, answer := range map[string]func() *http.Response{
		"in a 200 event stream": func() *http.Response { return nodeAnswer(http.StatusOK, "text/event-stream", refusalStream) },
		"in a stream with other lines": func() *http.Response {
			return nodeAnswer(http.StatusOK, "text/event-stream", ": keepalive\n\nevent: error\n"+refusalStream)
		},
		"as a plain 400": plainRefusal,
	} {
		t.Run(name, func(t *testing.T) {
			executed := executePrompt(t, promptWithPart(inlineImage), 0, answer)
			require.NoError(t, executed.err)

			isMiss, rejectCause := verifyMiss(t, executed, executed.stored)
			require.False(t, isMiss, "stored %s", executed.stored)
			require.Equal(t, host.ErrorTimeoutRejectNotErrorBody, rejectCause)
			isMiss, _ = verifyMiss(t, executed, receivedEnvelope(t, executed.forwarded))
			require.False(t, isMiss, "received %s", executed.forwarded)

			require.Equal(t, string(plain.stored), string(executed.stored))
			require.Equal(t, plain.result, executed.result)
			require.Zero(t, executed.result.InputTokens+executed.result.OutputTokens)
		})
	}
}

// Test flow:
//  1. Execute a request whose stream carries content, with and without a 400 after it.
//  2. Assert the stored bytes and both hashes are what the response processor alone makes of the stream, and the reported tokens are claimed.
//  3. Assert the verifier accepts only the one with the error as an error miss.
func TestAStreamWithContentIsStoredAsItCame(t *testing.T) {
	for name, testCase := range map[string]struct {
		body     string
		wantMiss bool
	}{
		"completion":          {body: streamedCompletion},
		"error after content": {body: strings.TrimSuffix(streamedCompletion, "data: [DONE]\n\n") + refusalStream, wantMiss: true},
	} {
		t.Run(name, func(t *testing.T) {
			executed := executePrompt(t, promptWithPart(inlineImage), 0, func() *http.Response {
				return nodeAnswer(http.StatusOK, "text/event-stream", testCase.body)
			})
			require.NoError(t, executed.err)

			processor := completionapi.NewExecutorResponseProcessor("devshard-e-1", false)
			processor.SetLogprobsOptimization(nil, true)
			require.NoError(t, completionapi.ProcessHTTPResponse(nodeAnswer(http.StatusOK, "text/event-stream", testCase.body), processor))
			wantStored, err := processor.GetResponseBytes()
			require.NoError(t, err)
			wantServedHash, err := processor.GetServedHash()
			require.NoError(t, err)
			wantHash := sha256.Sum256(wantStored)

			require.Equal(t, string(wantStored), string(executed.stored))
			require.Equal(t, wantHash[:], executed.result.ResponseHash)
			require.Equal(t, wantServedHash[:], executed.result.ServedHash)
			require.EqualValues(t, 7, executed.result.InputTokens)
			require.EqualValues(t, 1, executed.result.OutputTokens)

			isMiss, _ := verifyMiss(t, executed, executed.stored)
			require.Equal(t, testCase.wantMiss, isMiss)
		})
	}
}
