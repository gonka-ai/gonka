package engine

import (
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/filters"
)

// Test flow:
//  1. Stream reordered choices, UTF-8 reasoning and split tool arguments.
//  2. Check the decoded bytes, distinct named calls and top-level argument keys of choice zero.
func TestAttemptMeasuresServedTextFromChoiceZero(t *testing.T) {
	t.Parallel()
	const argumentHead = `{"a":`
	const argumentTail = `{"nested":"x:y"},"b":true}`
	const rawArguments = `{"b":0}`
	chunks := []string{
		`data: {"choices":[{"index":1,"delta":{"content":"ignore"}},{"index":0,"delta":{"content":"é","reasoning":"💡","reasoning_content":"ignore","tool_calls":[{"index":3,"function":{"name":"f","arguments":"{\"a\":"}}]}}]}` + "\n",
		`data: {"choices":[{"index":1,"delta":{"content":"ignore"}}]}` + "\n",
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"猫","tool_calls":[{"index":3,"function":{"name":"α","arguments":"{\"nested\":\"x:y\"},\"b\":true}"}},{"function":{"name":"g","arguments":{"b":0}}}]}}],"usage":false}`,
	}

	got := measureAttemptText(t, chunks, "", nil, 1<<20)

	want := ServedText{
		Measured:  true,
		Bytes:     uint64(len("é💡猫fαg") + len(argumentHead) + len(argumentTail) + len(rawArguments)),
		ToolCalls: 2,
		Arguments: 2,
	}
	require.Equal(t, want, got, "served text must count decoded UTF-8 bytes and tool fragments of choice zero")
}

// Test flow:
//  1. Deliver whole replies with and without competing deltas.
//  2. Check the bytes and tools the message contributes to the client stream.
func TestAttemptMeasuresAWholeReplyFromItsMessage(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name, event string
		want        ServedText
	}{
		{
			name:  "message alone",
			event: `{"choices":[{"index":0,"message":{"role":"assistant","content":"é","reasoning":"💡","tool_calls":[{"function":{"name":"f","arguments":"{\"a\":0}"}}]},"finish_reason":"stop"}]}`,
			want:  ServedText{Measured: true, Bytes: uint64(len(`é💡f{"a":0}`)), ToolCalls: 1, Arguments: 1},
		},
		{
			name:  "message beside a delta",
			event: `{"choices":[{"index":0,"delta":{"content":"dropped"},"message":{"content":"sent"}}]}`,
			want:  ServedText{Measured: true, Bytes: 4},
		},
		{
			name:  "null message beside a delta",
			event: `{"choices":[{"index":0,"delta":{"content":"sent"},"message":null}]}`,
			want:  ServedText{Measured: true, Bytes: 4},
		},
		{
			name:  "message of another choice",
			event: `{"choices":[{"index":1,"message":{"content":"ignore"}}]}`,
			want:  ServedText{Measured: true},
		},
		{
			name:  "message in an event with a field typed against the schema",
			event: `{"choices":[{"index":0,"message":{"content":"sent"}}],"usage":false}`,
			want:  ServedText{Measured: true, Bytes: 4},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got := measureAttemptText(t, []string{"data: " + testCase.event + "\n"}, "", nil, 1<<20)

			require.Equal(t, testCase.want, got, "served text must count what the streaming client was sent")
		})
	}
}

// Test flow:
//  1. Send split, truncated and oversized events with and without a transport error.
//  2. Check the retained byte count and whether the attempt reports measurement loss.
func TestAttemptMeasuresSplitAndInterruptedSSETails(t *testing.T) {
	t.Parallel()
	const initial = `data: {"choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n"
	const head = `data: {"choices":[{"index":0,"delta":{"con`
	const tail = `tent":"é"}}]}`
	tests := []struct {
		name          string
		chunks        []string
		transportTail string
		err           error
		limit         int64
		bytes         uint64
		unmeasured    bool
	}{
		{name: "event split across writes", chunks: []string{head, tail + "\n"}, limit: 1 << 20, bytes: 2},
		{name: "no final newline", chunks: []string{head, tail}, limit: 1 << 20, bytes: 2},
		{name: "readable tail with transport error", chunks: []string{head, tail}, err: io.ErrUnexpectedEOF, limit: 1 << 20, bytes: 2},
		{name: "readable tail held by transport", chunks: []string{initial}, transportTail: head + tail, err: io.ErrUnexpectedEOF, limit: 1 << 20, bytes: 4},
		{name: "truncated tail with transport error", chunks: []string{initial, head}, err: io.ErrUnexpectedEOF, limit: 1 << 20, bytes: 2, unmeasured: true},
		{name: "invalid event", chunks: []string{head + "\n", initial}, limit: 1 << 20, bytes: 2, unmeasured: true},
		{name: "carry overflow", chunks: []string{initial, "data: ", strings.Repeat("x", 20)}, limit: 16, bytes: 2, unmeasured: true},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got := measureAttemptText(t, testCase.chunks, testCase.transportTail, testCase.err, testCase.limit)

			require.Equal(t, ServedText{Measured: true, Unmeasured: testCase.unmeasured, Bytes: testCase.bytes}, got,
				"served text must preserve counted bytes and report any measurement loss")
		})
	}
}

// Test flow:
//  1. Deliver text with an unreadable tool name and malformed usage.
//  2. Check that fallback retains the text and reports lost tool data.
func TestAttemptMarksToolFieldLossAfterSSEFallback(t *testing.T) {
	t.Parallel()
	chunk := `data: {"choices":[{"index":0,"delta":{"content":"hi","tool_calls":[{"function":{"name":7}}]}}],"usage":false}` + "\n"

	got := measureAttemptText(t, []string{chunk}, "", nil, 1<<20)

	require.Equal(t, ServedText{Measured: true, Unmeasured: true, Bytes: 2}, got,
		"served text must report a lost tool field even when fallback decoded the event")
}

// Test flow:
//  1. Stream distinct named calls up to and just beyond the fold limit.
//  2. Check retained calls and keys and require measurement loss only beyond the limit.
//  3. Fold the same events and check that dropping an excess index still reports loss.
func TestAttemptMarksToolCallMeasurementLimit(t *testing.T) {
	t.Parallel()
	for _, testCase := range []int{filters.MaxIndexedElements, filters.MaxIndexedElements + 1} {
		t.Run(fmt.Sprint(testCase), func(t *testing.T) {
			count := testCase
			chunks := make([]string, 0, count)
			for index := range count {
				chunks = append(chunks, fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"name":"f","arguments":"{\"a\":0}"}}]}}]}`+"\n", index))
			}

			got := measureAttemptText(t, chunks, "", nil, 16)

			require.Equal(t, ServedText{Measured: true, Unmeasured: count > filters.MaxIndexedElements, Bytes: uint64(8 * count), ToolCalls: filters.MaxIndexedElements, Arguments: filters.MaxIndexedElements}, got,
				"served text must report loss when a distinct call exceeds the tool measurement limit")

			folder := filters.NewBodyFolder(filters.LogprobIntent{}, 1)
			for _, chunk := range chunks {
				_, err := folder.Write([]byte(chunk + "\n"))
				require.NoError(t, err)
			}
			folded := measureFoldedText(folder.Body(), got)
			require.Equal(t, count > filters.MaxIndexedElements, folded.Unmeasured)
			require.Equal(t, uint64(filters.MaxIndexedElements), folded.ToolCalls)
		})
	}
}

func measureAttemptText(t *testing.T, chunks []string, transportTail string, err error, limit int64) ServedText {
	t.Helper()
	reply := &servedStreamResponse{transportTail: transportTail}
	dispatch := &fakeDispatcher{receipt: true, chunks: chunks, response: reply, err: err}
	fixture := newAttemptFixture(dispatch, &fakeClassifier{})
	fixture.spec.Classifier = contentGate{
		streamClassifier: newSSEClassifier(testBudget(limit, limit, limit), testParticipant, false, nil),
		sink:             &attemptSink{},
	}
	fixture.spec.Events = make(chan AttemptEvent, len(chunks)+5)
	runAttempt(t.Context(), fixture.spec)

	require.Equal(t, 1, reply.bindings)
	return reply.facts.Text
}
