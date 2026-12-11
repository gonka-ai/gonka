package transport

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/host"
)

// Test flow:
//  1. Convert a host response carrying a receipt stamp to the inference response JSON and back.
//  2. Assert the stamp's height, hash and time survive, since the receipt is signed over them.
func TestAnInferenceResponseKeepsTheStampItsReceiptSigned(t *testing.T) {
	sent := &host.HostResponse{Nonce: 3, Receipt: []byte{1}, ObservedHeight: 260, ObservedBlockHash: []byte{0xaa}, ObservedTimeMs: 1_700_000_260_000}

	wire, err := HostResponseToJSON(sent)
	require.NoError(t, err)
	raw, err := json.Marshal(wire)
	require.NoError(t, err)
	var decoded InferenceResponse
	require.NoError(t, json.Unmarshal(raw, &decoded))
	received, err := HostResponseFromJSON(decoded)
	require.NoError(t, err)

	require.Equal(t, sent.ObservedHeight, received.ObservedHeight)
	require.Equal(t, sent.ObservedBlockHash, received.ObservedBlockHash)
	require.Equal(t, sent.ObservedTimeMs, received.ObservedTimeMs)
}

// Test flow:
//  1. Encode a receipt event carrying a stamp time as the host writes it, inside an SSE stream.
//  2. Parse the stream as the gateway does.
//  3. Assert the parsed response keeps the stamp time.
func TestAStreamedReceiptKeepsTheStampTimeItSigned(t *testing.T) {
	event, err := json.Marshal(map[string]any{"devshard_receipt": DevshardReceiptEvent{
		Nonce: 1, Receipt: []byte{1}, ObservedHeight: 260, ObservedBlockHash: []byte{0xaa}, ObservedTimeMs: 1_700_000_260_000,
	}})
	require.NoError(t, err)
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}

	result, err := client.parseSSEResponse(t.Context(), 0, strings.NewReader("data: "+string(event)+"\n\ndata: [DONE]\n\n"), nil, nil)

	require.NoError(t, err)
	require.Equal(t, int64(1_700_000_260_000), result.ObservedTimeMs)
}
