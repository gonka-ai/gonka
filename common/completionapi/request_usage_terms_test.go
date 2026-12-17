package completionapi

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPromptTextAndLongestStop(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		text bool
		stop uint64
	}{
		{
			name: "text content forms and UTF-8 stop list",
			body: `{"messages":[{},{"content":null},{"content":"text"},{"content":[{"type":"text","text":"text"}]}],"stop":["猫","xx",7,null]}`,
			text: true,
			stop: 3,
		},
		{
			name: "multimodal content and string stop",
			body: `{"messages":[{"content":[{"type":"text","text":"text"},{"type":"image_url"}]}],"stop":"é!"}`,
			stop: 3,
		},
		{
			name: "uppercase stop key does not name a stop",
			body: `{"messages":[],"STOP":"ignored"}`,
			text: true,
		},
		{
			name: "non-object message",
			body: `{"messages":[1]}`,
		},
		{
			name: "null message entry",
			body: `{"messages":[null]}`,
		},
		{
			name: "non-array messages",
			body: `{"messages":{}}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(tt.body), &body))
			require.Equal(t, tt.text, PromptIsText(body))
			require.Equal(t, tt.stop, LongestStopBytes(body))
		})
	}
}
