package poc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The largest honest response (500 leaves, depth 32, 4096 decode steps) fits
// the per-request limit with room to spare.
func TestProofResponseLimit_FitsHonestResponse(t *testing.T) {
	for _, tc := range []struct {
		n           int
		depth       uint32
		decodeSteps int64
	}{{200, 32, 0}, {500, 32, 0}, {200, 32, 4096}, {1, 1, 0}} {
		vec := DefaultKDim * 2
		if tc.decodeSteps > 0 {
			vec = int(tc.decodeSteps) + 1
		}
		hash := base64.StdEncoding.EncodeToString(make([]byte, 36))
		items := make([]map[string]any, tc.n)
		for i := range items {
			proof := make([]string, tc.depth)
			for j := range proof {
				proof[j] = hash
			}
			items[i] = map[string]any{
				"leaf_index":   uint32(4294967295),
				"nonce_value":  int32(-2147483648),
				"vector_bytes": base64.StdEncoding.EncodeToString(make([]byte, vec)),
				"proof":        proof,
			}
		}
		body, err := json.Marshal(map[string]any{
			"proofs":         items,
			"signer_address": "gonka1" + strings.Repeat("q", 58),
			"timestamp":      int64(1 << 62),
			"signature":      base64.StdEncoding.EncodeToString(make([]byte, 64)),
		})
		require.NoError(t, err)
		limit := proofResponseLimit(tc.n, tc.depth, tc.decodeSteps)
		require.Less(t, int64(len(body))*3/2, limit, "n=%d depth=%d steps=%d body=%d", tc.n, tc.depth, tc.decodeSteps, len(body))
	}
}

// Items beyond what the request can need no longer fit: 64 MiB of [{},...]
// used to decode into ~3 GiB of heap.
func TestProofResponseLimit_BoundsAmplifiedBody(t *testing.T) {
	require.LessOrEqual(t, proofResponseLimit(200, 32, 0), int64(1<<20))
	require.Equal(t, int64(maxProofResponseBytes), proofResponseLimit(1<<30, 32, 1<<40))
}

// A validatee's [{},{},...] stops at the per-request limit instead of being
// decoded item by item up to 64 MiB.
func TestFetchAndVerifyProofs_EmptyItemFloodCut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"proofs":[`+strings.Repeat(`{},`, 1<<20)+`{}]}`)
	}))
	defer srv.Close()

	client := &ProofClient{httpClient: srv.Client(), recorder: bodyCapRecorder()}
	_, err := client.FetchAndVerifyProofs(context.Background(), srv.URL, ProofRequest{
		Count: 1 << 20, TreeDepth: 32, LeafIndices: []uint32{1, 2, 3}, ParticipantAddress: "victim",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "decode response")
}
