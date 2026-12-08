package devshard

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCanonicalPromptShapeLimits(t *testing.T) {
	nested := func(depth int) []byte {
		return []byte(strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth))
	}
	composites := func(count int) []byte {
		return []byte("[" + strings.Repeat("{},", count-2) + "{}]")
	}
	for _, data := range [][]byte{nested(maxPromptDepth), composites(maxPromptContainers)} {
		_, err := CanonicalPromptHash(data)
		require.NoError(t, err)
	}
	for _, data := range [][]byte{nested(maxPromptDepth + 1), composites(maxPromptContainers + 1)} {
		_, err := CanonicalPromptHash(data)
		require.ErrorIs(t, err, ErrPromptShape)
		_, err = CanonicalizeJSON(data)
		require.ErrorIs(t, err, ErrPromptShape)
		_, err = InspectPromptCommitment(data, false)
		require.NoError(t, err)
	}
}

func TestCanonicalPromptLegacyParity(t *testing.T) {
	inputs := [][]byte{
		[]byte(`{"z":{"b":1,"a":-0},"a":[1e21,1e-8,9007199254740993,true,null],"\u0061":[1e-7,"<&\u2028\ud800"]}`),
		[]byte(`[{}, [], {"<":"\/"}]`),
		[]byte(`"root"`),
		[]byte{'"', 255, '"'},
	}
	for _, data := range inputs {
		var legacy any
		require.NoError(t, json.Unmarshal(data, &legacy))
		var out bytes.Buffer
		encoder := json.NewEncoder(&out)
		encoder.SetEscapeHTML(false)
		require.NoError(t, encoder.Encode(legacy))
		expected := bytes.TrimSuffix(out.Bytes(), []byte{'\n'})
		canonical, err := CanonicalizeJSON(data)
		require.NoError(t, err)
		require.Equal(t, expected, canonical)
		hash, err := CanonicalPromptHash(data)
		require.NoError(t, err)
		expectedHash := sha256.Sum256(expected)
		require.Equal(t, expectedHash[:], hash)
	}
	for _, data := range []string{`{"x":1e999,"x":1}`, `[1,]`, `{} {}`, `{"a":1,}`} {
		_, err := CanonicalizeJSON([]byte(data))
		require.Error(t, err)
	}
}

func TestInspectPromptCommitmentTokenLimit(t *testing.T) {
	for _, tt := range []struct {
		prompt string
		want   uint64
	}{
		{`{"max_tokens":3.9,"max_completion_tokens":5}`, 3},
		{`{"max_tokens":3,"max_tokens":null,"max_completion_tokens":5}`, 5},
		{`{"MAX_TOKENS":3,"max_completion_tokens":5}`, 5},
	} {
		got, err := InspectPromptCommitment([]byte(tt.prompt), true)
		require.NoError(t, err)
		require.True(t, got.HasRequestShape)
		require.NotNil(t, got.TokenLimit)
		require.Equal(t, tt.want, *got.TokenLimit)
	}
}

func TestCanonicalizeJSON_SortsKeys(t *testing.T) {
	// Keys in different order must produce identical output.
	a := []byte(`{"b":2,"a":1}`)
	b := []byte(`{"a":1,"b":2}`)

	ca, err := CanonicalizeJSON(a)
	require.NoError(t, err)
	cb, err := CanonicalizeJSON(b)
	require.NoError(t, err)
	require.Equal(t, ca, cb)
}

func TestCanonicalizeJSON_NoTrailingNewline(t *testing.T) {
	data := []byte(`{"key":"value"}`)
	result, err := CanonicalizeJSON(data)
	require.NoError(t, err)
	require.NotEqual(t, byte('\n'), result[len(result)-1], "trailing newline must be trimmed")
}

func TestCanonicalizeJSON_Idempotent(t *testing.T) {
	data := []byte(`{"z":3,"a":1,"m":2}`)
	first, err := CanonicalizeJSON(data)
	require.NoError(t, err)
	second, err := CanonicalizeJSON(first)
	require.NoError(t, err)
	require.Equal(t, first, second)
}

func TestCanonicalizeJSON_InvalidJSON(t *testing.T) {
	_, err := CanonicalizeJSON([]byte("not json"))
	require.Error(t, err)
}

func TestCanonicalPromptHash_Deterministic(t *testing.T) {
	prompt := []byte(`{"model":"llama","messages":[{"role":"user","content":"hello"}]}`)

	h1, err := CanonicalPromptHash(prompt)
	require.NoError(t, err)
	h2, err := CanonicalPromptHash(prompt)
	require.NoError(t, err)
	require.Equal(t, h1, h2)
}

func TestCanonicalPromptHash_KeyOrderIndependent(t *testing.T) {
	// Same content, different key order.
	a := []byte(`{"model":"llama","messages":[{"role":"user","content":"hello"}]}`)
	b := []byte(`{"messages":[{"role":"user","content":"hello"}],"model":"llama"}`)

	ha, err := CanonicalPromptHash(a)
	require.NoError(t, err)
	hb, err := CanonicalPromptHash(b)
	require.NoError(t, err)
	require.Equal(t, ha, hb, "same content with different key order must produce same hash")
}

func TestCanonicalPromptHash_MatchesCanonicalThenSha256(t *testing.T) {
	// Verify the hash equals sha256(canonicalize(prompt)) -- the contract
	// that user SDK, host, engine storage, and validator all rely on.
	prompt := []byte(`{"model":"llama","messages":[{"role":"user","content":"test"}]}`)

	canonical, err := CanonicalizeJSON(prompt)
	require.NoError(t, err)
	expected := sha256.Sum256(canonical)

	hash, err := CanonicalPromptHash(prompt)
	require.NoError(t, err)
	require.Equal(t, expected[:], hash)
}

func TestCanonicalPromptHash_WhitespaceInsensitive(t *testing.T) {
	compact := []byte(`{"model":"llama","messages":[{"role":"user","content":"hi"}]}`)
	spaced := []byte(`{ "model" : "llama" , "messages" : [ { "role" : "user" , "content" : "hi" } ] }`)

	hc, err := CanonicalPromptHash(compact)
	require.NoError(t, err)
	hs, err := CanonicalPromptHash(spaced)
	require.NoError(t, err)
	require.Equal(t, hc, hs, "whitespace differences must not affect hash")
}

func TestCanonicalPromptHash_DiffersFromRawSha256(t *testing.T) {
	// Canonicalization sorts keys, so raw sha256 of unsorted JSON differs.
	unsorted := []byte(`{"b":2,"a":1}`)

	raw := sha256.Sum256(unsorted)
	canonical, err := CanonicalPromptHash(unsorted)
	require.NoError(t, err)
	require.NotEqual(t, raw[:], canonical, "raw sha256 of unsorted JSON must differ from canonical hash")
}

func TestCanonicalizeJSON_PreservesArrayOrder(t *testing.T) {
	data := []byte(`{"arr":[3,1,2]}`)
	result, err := CanonicalizeJSON(data)
	require.NoError(t, err)

	var parsed map[string]interface{}
	require.NoError(t, json.Unmarshal(result, &parsed))
	arr := parsed["arr"].([]interface{})
	require.Equal(t, float64(3), arr[0])
	require.Equal(t, float64(1), arr[1])
	require.Equal(t, float64(2), arr[2])
}

func TestCanonicalPromptHash_StoredPayloadMatchesDirectHash(t *testing.T) {
	// Simulates the full lifecycle:
	// 1. User computes CanonicalPromptHash(original) -> stored in MsgStartInference.PromptHash
	// 2. Engine stores CanonicalizeJSON(original) as prompt payload
	// 3. Validator fetches stored payload and computes sha256(payload)
	// 4. Validator compares sha256(payload) == PromptHash
	//
	// This must hold for hash verification to pass.
	original := []byte(`{"model":"llama","messages":[{"role":"user","content":"prompt"}]}`)

	// Step 1: user side
	promptHash, err := CanonicalPromptHash(original)
	require.NoError(t, err)

	// Step 2: engine stores canonical form
	stored, err := CanonicalizeJSON(original)
	require.NoError(t, err)

	// Step 3+4: validator computes sha256 of stored payload
	validatorHash := sha256.Sum256(stored)
	require.Equal(t, promptHash, validatorHash[:],
		"validator sha256(stored_canonical) must equal user CanonicalPromptHash(original)")
}

func TestJSONNumericUint64(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want uint64
		ok   bool
	}{
		{"float64_positive_integer", float64(512), 512, true},
		{"float64_zero", float64(0), 0, true},
		{"float64_max_safe", float64(1 << 32), 1 << 32, true},
		{"float64_fractional", 0.5, 0, false},
		{"float64_negative", -1.0, 0, false},
		{"int_positive", 100, 100, true},
		{"int_zero", 0, 0, true},
		{"int_negative", -5, 0, false},
		{"int64_positive", int64(200), 200, true},
		{"int64_negative", int64(-1), 0, false},
		{"uint64", uint64(999), 999, true},
		{"json_Number_int", json.Number("42"), 42, true},
		{"json_Number_zero", json.Number("0"), 0, true},
		{"json_Number_negative", json.Number("-3"), 0, false},
		{"json_Number_garbage", json.Number("abc"), 0, false},
		{"json_Number_fractional", json.Number("0.5"), 0, false},
		{"string", "100", 0, false},
		{"bool", true, 0, false},
		{"nil", nil, 0, false},
		{"slice", []int{1, 2}, 0, false},
		{"map", map[string]int{"x": 1}, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := JSONNumericUint64(c.in)
			require.Equal(t, c.ok, ok, "ok mismatch")
			require.Equal(t, c.want, got, "value mismatch")
		})
	}
}
