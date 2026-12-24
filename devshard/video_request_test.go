package devshard

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Classify bodies of a video request, a chat request and broken input.
//  2. Assert only a text prompt without messages asks for a video.
func TestOnlyATextPromptWithoutMessagesAsksForAVideo(t *testing.T) {
	for name, testCase := range map[string]struct {
		body string
		want bool
	}{
		"video":                    {`{"model":"m","prompt":"a cat","width":1280,"height":720}`, true},
		"chat":                     {`{"model":"m","messages":[{"role":"user","content":"hi"}]}`, false},
		"chat that says prompt":    {`{"messages":[{"role":"user","content":"prompt"}]}`, false},
		"chat with a prompt field": {`{"prompt":"a cat","messages":[]}`, false},
		"prompt of token ids":      {`{"prompt":[1,2,3]}`, false},
		"null prompt":              {`{"prompt":null}`, false},
		"broken":                   {`{"prompt":"a cat"`, false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, testCase.want, IsVideoRequest([]byte(testCase.body)))
		})
	}
}
