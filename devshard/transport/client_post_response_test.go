package transport

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
)

func TestHTTPClient_POSTResponseSizeLimit(t *testing.T) {
	requests := []struct {
		name string
		send func(*testing.T, *HTTPClient) error
	}{
		{"inference", func(t *testing.T, c *HTTPClient) error {
			_, err := c.Send(t.Context(), host.HostRequest{Nonce: 1}, nil, nil)
			return err
		}},
		{"verify timeout", func(t *testing.T, c *HTTPClient) error {
			_, err := c.SendVerifyTimeout(t.Context(), VerifyTimeoutRequest{})
			return err
		}},
		{"verify error miss", func(t *testing.T, c *HTTPClient) error {
			_, err := c.SendVerifyErrorMiss(t.Context(), VerifyErrorMissRequest{})
			return err
		}},
		{"challenge", func(t *testing.T, c *HTTPClient) error {
			_, _, err := c.ChallengeReceipt(t.Context(), 1, nil, nil)
			return err
		}},
		{"challenge wires", func(t *testing.T, c *HTTPClient) error {
			_, _, err := c.ChallengeReceiptWires(t.Context(), 1, nil, nil, nil)
			return err
		}},
		{"gossip nonce acknowledgement", func(t *testing.T, c *HTTPClient) error {
			return c.GossipNonce(t.Context(), 1, nil, nil, 0)
		}},
		{"gossip transactions acknowledgement", func(t *testing.T, c *HTTPClient) error {
			return c.GossipTxs(t.Context(), nil)
		}},
		{"challenge catch-up acknowledgement", func(t *testing.T, c *HTTPClient) error {
			return c.ChallengeCatchUp(t.Context(), 1, nil, "")
		}},
		{"single-attempt height sync", func(t *testing.T, c *HTTPClient) error {
			_, err := c.SeedHeightSync(t.Context())
			return err
		}},
	}

	body := "{}" + strings.Repeat(" ", MaxJSONResponseBytes-1)
	for _, tc := range []struct {
		name string
		body string
		err  error
	}{
		{"at limit", body[:MaxJSONResponseBytes], nil},
		{"over limit", body, ErrResponseBodyTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				// Send the headers before writing the body so the client has no Content-Length.
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(server.Close)
			cfg := allowRetiredHTTP(DefaultClientConfig())
			cfg.HeightSyncPeerTips = NewHeightSyncPeerTips()
			client := NewHTTPClient(server.URL, "escrow-1", testutil.MustGenerateKey(t), cfg)

			for _, request := range requests {
				t.Run(request.name, func(t *testing.T) {
					require.ErrorIs(t, request.send(t, client), tc.err)
				})
			}
		})
	}
}

func TestReadPostResponseBody_DiscardStopsAtLimit(t *testing.T) {
	input := &countingReader{r: &endlessReader{fill: 'x'}}
	body, err := readPostResponseBody(io.NopCloser(input), true)
	require.ErrorIs(t, err, ErrResponseBodyTooLarge)
	require.Nil(t, body)
	require.EqualValues(t, MaxJSONResponseBytes+1, input.n)
}
