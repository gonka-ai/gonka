package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"devshard/storage"
	"devshard/transport"
	"devshard/types"
)

// A cold bind peeks at the start proof before any session exists, for any
// group peer. The peek holds the request to PageLimits; a malformed body keeps
// the existing decode error.
func TestBindGroupPeerFromBody_BoundsTheStartProof(t *testing.T) {
	mgr := NewHostManager(storage.NewMemory(), mustGenerateKey(t), nil, nil, nil, "v5", nil, nil, nil)
	t.Cleanup(func() { _ = mgr.Close() })

	bind := func(body []byte) *echo.HTTPError {
		t.Helper()
		srv, err := mgr.bindGroupPeerFromBody("9711", "gonka1peer", body)
		require.Nil(t, srv)
		var he *echo.HTTPError
		require.True(t, errors.As(err, &he), "want an HTTP error, got %v", err)
		require.Equal(t, http.StatusBadRequest, he.Code)
		return he
	}
	message := func(he *echo.HTTPError) string {
		s, _ := he.Message.(string)
		return s
	}

	tooMany := []byte(`{"diffs":[` + strings.TrimSuffix(strings.Repeat(`{},`, transport.PageLimits.Diffs+1), ",") + `]}`)
	require.Contains(t, message(bind(tooMany)), "decode limit")
	folded := bytes.Replace(tooMany, []byte(`"diffs"`), []byte(`"diffſ"`), 1)
	require.Contains(t, message(bind(folded)), "decode limit")

	half := bytes.Repeat([]byte{0x12, 0x00}, transport.PageLimits.Txs/2+1)
	overTxs, err := json.Marshal(transport.ChallengeReceiptRequest{Diffs: []transport.DiffJSON{{Nonce: 1, Txs: half}, {Nonce: 2, Txs: half}}})
	require.NoError(t, err)
	he := bind(overTxs)
	require.Contains(t, message(he), types.ErrDecodeLimit.Error())

	for _, body := range []string{`{"diffs":[`, `{"diffs":7}`} {
		require.Equal(t, "invalid json", message(bind([]byte(body))), body)
	}
}
