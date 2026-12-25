//go:build devshard_test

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
//  3. Assert each answer gets a signed yes. A busy store applied nothing, so it has shown no start.
func TestARefusalCheckVotesYesOnAnAnsweredErrorIncludingStorageBusy(t *testing.T) {
	srv, root := newRefusalJournalServerClock(t, 4, false)
	req := refusalPayloadRequest()
	for _, answer := range []struct {
		name string
		err  error
	}{
		{name: "http 500", err: &transport.UpstreamStatusError{StatusCode: http.StatusInternalServerError, Body: "boom"}},
		{name: "http 404", err: &transport.UpstreamStatusError{StatusCode: http.StatusNotFound, Body: "inference not found"}},
		{name: "storage busy", err: &transport.UpstreamStatusError{StatusCode: http.StatusServiceUnavailable, DevshardError: transport.DevshardErrorStorageBusy}},
	} {
		t.Run(answer.name, func(t *testing.T) {
			srv.Host().ForgetTimeoutVote(1, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
			exec := &recordingExecutor{t: t, nonce: 1, root: root, answerErr: answer.err}
			srv.SetPeerClients(map[int]transport.HostPeerClient{1: exec})

			resp, err := srv.ServeVerifyTimeout(context.Background(), req)

			require.NoError(t, err)
			require.True(t, resp.Accept)
			require.NotEmpty(t, resp.Signature)
			require.False(t, errors.Is(err, context.DeadlineExceeded))
		})
	}
}
