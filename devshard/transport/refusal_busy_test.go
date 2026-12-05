package transport_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/transport"
	"devshard/types"
)

// Test flow:
//  1. Serve a refusal check on a verifier whose journal the executor matches, once per executor answer to the payload challenge.
//  2. Answer it with HTTP 500, with HTTP 404, and with the 503 storage_busy answer a store that applied nothing sends.
//  3. Assert 500 and 404 get a signed yes vote, and storage busy gets no vote at all: the check returns the busy answer, so the gateway asks again.
func TestARefusalCheckVotesYesOnAnAnsweredErrorButNotOnStorageBusy(t *testing.T) {
	srv, root := newRefusalJournalServerClock(t, 4, false)
	req := refusalPayloadRequest()
	for _, tc := range []struct {
		name   string
		answer error
		vote   bool
	}{
		{name: "http 500", answer: &transport.UpstreamStatusError{StatusCode: http.StatusInternalServerError, Body: "boom"}, vote: true},
		{name: "http 404", answer: &transport.UpstreamStatusError{StatusCode: http.StatusNotFound, Body: "inference not found"}, vote: true},
		{name: "storage busy", answer: &transport.UpstreamStatusError{StatusCode: http.StatusServiceUnavailable, DevshardError: transport.DevshardErrorStorageBusy}, vote: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv.Host().ForgetTimeoutVote(1, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
			exec := &recordingExecutor{t: t, nonce: 1, root: root, answerErr: tc.answer}
			srv.SetPeerClients(map[int]transport.HostPeerClient{1: exec})

			resp, err := srv.ServeVerifyTimeout(context.Background(), req)

			if !tc.vote {
				require.Nil(t, resp)
				require.True(t, transport.IsStorageBusy(err), "err = %v, want the storage busy answer", err)
				return
			}
			require.NoError(t, err)
			require.True(t, resp.Accept)
			require.NotEmpty(t, resp.Signature)
			require.False(t, errors.Is(err, context.DeadlineExceeded))
		})
	}
}
