package engine

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/user"
)

func TestAttemptMeasuresServedTextFromChoiceZero(t *testing.T) {
	const argumentHead = `{"a":`
	const argumentTail = `{"nested":"x:y"},"b":true}`
	const rawArguments = `{"b":0}`
	chunks := []string{
		`data: {"choices":[{"index":1,"delta":{"content":"ignore"}},{"index":0,"delta":{"content":"é","reasoning":"💡","reasoning_content":"ignore","tool_calls":[{"index":3,"function":{"name":"f","arguments":"{\"a\":"}}]}}]}` + "\n",
		`data: {"choices":[{"index":1,"delta":{"content":"ignore"}}]}` + "\n",
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"猫","tool_calls":[{"index":3,"function":{"name":"α","arguments":"{\"nested\":\"x:y\"},\"b\":true}"}},{"function":{"name":"g","arguments":{"b":0}}}]}}],"usage":false}`,
	}

	got := measureAttemptText(t, chunks, "", nil, 1<<20)

	want := user.ServedText{
		Measured:  true,
		Bytes:     uint64(len("é💡猫fαg") + len(argumentHead) + len(argumentTail) + len(rawArguments)),
		ToolCalls: 2,
		Arguments: 2,
	}
	require.Equal(t, want, got, "served text must count decoded UTF-8 bytes and tool fragments of choice zero")
}

// The client filter turns a present message into the chunks a streaming client reads and drops the delta beside it.
func TestAttemptMeasuresAWholeReplyFromItsMessage(t *testing.T) {
	for _, tc := range []struct {
		name, event string
		want        user.ServedText
	}{
		{
			name:  "message alone",
			event: `{"choices":[{"index":0,"message":{"role":"assistant","content":"é","reasoning":"💡","tool_calls":[{"function":{"name":"f","arguments":"{\"a\":0}"}}]},"finish_reason":"stop"}]}`,
			want:  user.ServedText{Measured: true, Bytes: uint64(len(`é💡f{"a":0}`)), ToolCalls: 1, Arguments: 1},
		},
		{
			name:  "message beside a delta",
			event: `{"choices":[{"index":0,"delta":{"content":"dropped"},"message":{"content":"sent"}}]}`,
			want:  user.ServedText{Measured: true, Bytes: 4},
		},
		{
			name:  "null message beside a delta",
			event: `{"choices":[{"index":0,"delta":{"content":"sent"},"message":null}]}`,
			want:  user.ServedText{Measured: true, Bytes: 4},
		},
		{
			name:  "message of another choice",
			event: `{"choices":[{"index":1,"message":{"content":"ignore"}}]}`,
			want:  user.ServedText{Measured: true},
		},
		{
			name:  "message in an event with a field typed against the schema",
			event: `{"choices":[{"index":0,"message":{"content":"sent"}}],"usage":false}`,
			want:  user.ServedText{Measured: true, Bytes: 4},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := measureAttemptText(t, []string{"data: " + tc.event + "\n"}, "", nil, 1<<20)

			require.Equal(t, tc.want, got, "served text must count what the streaming client was sent")
		})
	}
}

func TestAttemptMeasuresSplitAndInterruptedSSETails(t *testing.T) {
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
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := measureAttemptText(t, tt.chunks, tt.transportTail, tt.err, tt.limit)

			require.Equal(t, user.ServedText{Measured: true, Unmeasured: tt.unmeasured, Bytes: tt.bytes}, got,
				"served text must preserve counted bytes and report any measurement loss")
		})
	}
}

func TestAttemptMarksToolFieldLossAfterSSEFallback(t *testing.T) {
	chunk := `data: {"choices":[{"index":0,"delta":{"content":"hi","tool_calls":[{"function":{"name":7}}]}}],"usage":false}` + "\n"

	got := measureAttemptText(t, []string{chunk}, "", nil, 1<<20)

	require.Equal(t, user.ServedText{Measured: true, Unmeasured: true, Bytes: 2}, got,
		"served text must report a lost tool field even when fallback decoded the event")
}

func TestAttemptMarksToolCallMeasurementLimit(t *testing.T) {
	for _, count := range []int{1024, 1025} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			chunks := make([]string, 0, count)
			for index := range count {
				chunks = append(chunks, fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"name":"f","arguments":"{\"a\":0}"}}]}}]}`+"\n", index))
			}

			got := measureAttemptText(t, chunks, "", nil, 16)

			require.Equal(t, user.ServedText{Measured: true, Unmeasured: count > 1024, Bytes: uint64(8 * count), ToolCalls: 1024, Arguments: 1024}, got,
				"served text must report loss when a distinct call exceeds the tool measurement limit")
		})
	}
}

func measureAttemptText(t *testing.T, chunks []string, transportTail string, err error, limit int64) user.ServedText {
	t.Helper()
	reply := &servedStreamResponse{transportTail: transportTail}
	dispatch := &fakeDispatcher{receipt: true, chunks: chunks, response: reply, err: err}
	fixture := newAttemptFixture(dispatch, &fakeClassifier{})
	fixture.spec.Classifier = contentGate{
		streamClassifier: newSSEClassifier(testBudget(limit, limit, limit), testParticipant, false, nil),
		sink:             &attemptSink{},
	}
	fixture.spec.Events = make(chan AttemptEvent, len(chunks)+5)
	runAttempt(context.Background(), fixture.spec)

	require.Equal(t, 1, reply.bindings)
	return reply.facts.Text
}
