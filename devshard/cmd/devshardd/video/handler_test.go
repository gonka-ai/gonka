package video

import (
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/transport"
)

type ownerOf map[string]string

func (o ownerOf) EscrowOwner(escrowID string) (string, error) {
	owner, isKnown := o[escrowID]
	if !isKnown {
		return "", errors.New("no session")
	}
	return owner, nil
}

func signedCall(t *testing.T, server *echo.Echo, signer signing.Signer, method, path string, signed []byte, signedAt time.Time, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, nil)
	if signer != nil {
		signature, err := transport.SignRequest(signer, testEscrow, signed, signedAt.Unix())
		require.NoError(t, err)
		request.Header.Set(transport.HeaderSignature, hex.EncodeToString(signature))
		request.Header.Set(transport.HeaderTimestamp, strconv.FormatInt(signedAt.Unix(), 10))
	}
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request)
	return recorder
}

func serveOneVideo(t *testing.T, owner signing.Signer) *echo.Echo {
	t.Helper()
	runner, library := newTestRunner(t, scriptedNode(`{"status":"completed"}`), t.TempDir(), 1)
	_, err := runner.Generate(testContext(t), catTask(7), lockTestNode)
	require.NoError(t, err)

	server := echo.New()
	NewHandler(library, ownerOf{testEscrow: owner.Address()}, signing.NewSecp256k1Verifier()).Register(server.Group(""))
	return server
}

// Test flow:
//  1. Read a finished video as its owner: the state, the whole file, a range, then delete it.
//  2. Assert each answer, and that nothing is left after the delete.
func TestTheOwnerReadsAndDeletesItsVideo(t *testing.T) {
	owner := testutil.MustGenerateKey(t)
	server := serveOneVideo(t, owner)
	const path = "/sessions/42/videos/7"
	now := time.Now()

	state := signedCall(t, server, owner, http.MethodGet, path, []byte("GET /videos/7"), now)
	require.Equal(t, http.StatusOK, state.Code)
	require.Contains(t, state.Body.String(), `"status":"completed"`)

	whole := signedCall(t, server, owner, http.MethodGet, path+"/content", []byte("GET /videos/7/content"), now)
	require.Equal(t, http.StatusOK, whole.Code)
	require.Equal(t, videoContentType, whole.Header().Get(echo.HeaderContentType))
	require.Equal(t, movie, whole.Body.String())

	part := signedCall(t, server, owner, http.MethodGet, path+"/content", []byte("GET /videos/7/content"), now, "Range", "bytes=0-2")
	require.Equal(t, http.StatusPartialContent, part.Code)
	require.Equal(t, movie[:3], part.Body.String())

	require.Equal(t, http.StatusNoContent, signedCall(t, server, owner, http.MethodDelete, path, []byte("DELETE /videos/7"), now).Code)
	require.Equal(t, http.StatusNotFound, signedCall(t, server, owner, http.MethodGet, path, []byte("GET /videos/7"), now).Code)
	require.Equal(t, http.StatusNotFound, signedCall(t, server, owner, http.MethodGet, path+"/content", []byte("GET /videos/7/content"), now).Code)
}

// Test flow:
//  1. Ask for the video as a stranger, unsigned, with an old signature, and with a signature made for another request.
//  2. Assert none of them is served.
func TestNobodyElseReachesAVideo(t *testing.T) {
	owner, stranger := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	server := serveOneVideo(t, owner)
	const content = "/sessions/42/videos/7/content"
	now := time.Now()

	for name, testCase := range map[string]struct {
		signer   signing.Signer
		method   string
		path     string
		signed   string
		signedAt time.Time
		want     int
	}{
		"stranger":                  {stranger, http.MethodGet, content, "GET /videos/7/content", now, http.StatusForbidden},
		"unsigned":                  {nil, http.MethodGet, content, "", now, http.StatusUnauthorized},
		"old signature":             {owner, http.MethodGet, content, "GET /videos/7/content", now.Add(-time.Hour), http.StatusUnauthorized},
		"signature of the state":    {owner, http.MethodGet, content, "GET /videos/7", now, http.StatusForbidden},
		"signature of another one":  {owner, http.MethodGet, content, "GET /videos/8/content", now, http.StatusForbidden},
		"signature of a read":       {owner, http.MethodDelete, "/sessions/42/videos/7", "GET /videos/7", now, http.StatusForbidden},
		"another escrow":            {owner, http.MethodGet, "/sessions/43/videos/7", "GET /videos/7", now, http.StatusNotFound},
		"a nonce that is no number": {owner, http.MethodGet, "/sessions/42/videos/..%2F7", "GET /videos/7", now, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			answer := signedCall(t, server, testCase.signer, testCase.method, testCase.path, []byte(testCase.signed), testCase.signedAt)
			require.Equal(t, testCase.want, answer.Code)
			require.NotContains(t, answer.Body.String(), movie)
		})
	}
}
