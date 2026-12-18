package transport

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	json "github.com/goccy/go-json"
	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
)

// Test flow:
//  1. Classify wrapped local, HTTP and Connect gap errors.
//  2. Reject untagged messages, unrelated preconditions and tags with the wrong status.
func TestIsReconcileGap(t *testing.T) {
	rpcGap := connect.NewError(connect.CodeFailedPrecondition, errors.New("missing prefix"))
	rpcGap.Meta().Set(HeaderDevshardError, DevshardErrorReconcileGap)
	wrongCode := connect.NewError(connect.CodeInternal, errors.New("missing prefix"))
	wrongCode.Meta().Set(HeaderDevshardError, DevshardErrorReconcileGap)
	for _, testCase := range []struct {
		name string
		err  error
		gap  bool
	}{
		{"local", fmt.Errorf("apply: %w", host.ErrReconcileGap), true},
		{"HTTP", &UpstreamStatusError{StatusCode: http.StatusPreconditionFailed, DevshardError: DevshardErrorReconcileGap}, true},
		{"Connect", fmt.Errorf("send: %w", rpcGap), true},
		{"nil", nil, false},
		{"message only", errors.New(host.ErrReconcileGap.Error()), false},
		{"Connect message only", connect.NewError(connect.CodeFailedPrecondition, errors.New(host.ErrReconcileGap.Error())), false},
		{"wrong Connect code", wrongCode, false},
		{"wrong HTTP status", &UpstreamStatusError{StatusCode: http.StatusInternalServerError, DevshardError: DevshardErrorReconcileGap}, false},
		{"unrelated precondition", &UpstreamStatusError{StatusCode: http.StatusPreconditionFailed, DevshardError: DevshardErrorEscrowNotFound}, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.gap, IsReconcileGap(testCase.err))
		})
	}
}

// Test flow:
//  1. Send a signed catch-up beginning at nonce 2 to an empty host.
//  2. Verify the HTTP response identifies a reconcile gap and applies no diff.
func TestHandleInference_ReconcileGapIsStructured(t *testing.T) {
	env := setupServerEnv(t)
	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 2, []*types.DevshardTx{})
	diffJSON, err := DiffToJSON(diff)
	require.NoError(t, err)
	body, err := json.Marshal(InferenceRequest{Diffs: []DiffJSON{diffJSON}, Nonce: 2})
	require.NoError(t, err)
	ts := time.Now().Unix()
	sig, err := SignRequest(env.userSigner, "escrow-1", body, ts)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, testRoutePrefix+"/sessions/escrow-1/chat/completions", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	rec := httptest.NewRecorder()

	env.echo.ServeHTTP(rec, req)

	require.Equal(t, http.StatusPreconditionFailed, rec.Code, rec.Body.String())
	require.Equal(t, DevshardErrorReconcileGap, rec.Header().Get(HeaderDevshardError))
	require.Zero(t, env.server.Host().LatestNonce())
}
