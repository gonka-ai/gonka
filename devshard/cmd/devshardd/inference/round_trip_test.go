package inference

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"strings"
	"testing"

	devshardpkg "devshard"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Execute requests whose raw text reads differently from their canonical form: an escaped key, a second spelling, a number no float holds.
//  2. Validate each finish against what the executor stored.
//  3. Assert the finish claims a made video's tokens or nothing, and no honest executor gets an invalid vote.
func TestAnHonestExecutorIsNeverVotedInvalid(t *testing.T) {
	withField := func(field string) string {
		return strings.Replace(videoPrompt, `"model":"m"`, `"model":"m",`+field, 1)
	}
	for name, testCase := range map[string]struct {
		prompt     string
		wantTokens uint64
	}{
		"a plain video":             {videoPrompt, videoCostTokens},
		"an escaped key":            {strings.Replace(videoPrompt, `"prompt"`, `"\u0070rompt"`, 1), videoCostTokens},
		"a repeated field":          {withField(`"fps":1`), videoCostTokens},
		"a null twin of the prompt": {strings.Replace(videoPrompt, `"width"`, `"Prompt":null,"width"`, 1), 0},
		"null messages":             {withField(`"messages":null`), 0},
		"a seed no float holds":     {withField(`"seed":9223372036854775807`), 0},
		"a chat with a media link":  {promptWithPart(linkedImage), 0},
		"an escaped media link":     {strings.Replace(promptWithPart(linkedImage), `"image_url":`, `"image\u005furl":`, 1), 0},
	} {
		t.Run(name, func(t *testing.T) {
			engine, _ := videoTestEngine(t, finishedVideoNode(), 1)
			finish, err := engine.Execute(runContext(t), devshardpkg.ExecuteRequest{InferenceID: 7, EscrowID: "42", Model: "m", Prompt: []byte(testCase.prompt)})
			require.NoError(t, err)
			require.Equal(t, testCase.wantTokens, finish.OutputTokens)
			storedPrompt, storedResponse, err := engine.payloadRead.Retrieve(context.Background(), "42", 7, 0)
			require.NoError(t, err)
			signedHash, err := devshardpkg.CanonicalPromptHash([]byte(testCase.prompt))
			require.NoError(t, err)
			storedHash := sha256.Sum256(storedPrompt)
			require.Equal(t, signedHash, storedHash[:])

			validated := validateStoredClaim(string(storedPrompt), string(storedResponse), finish.InputTokens, finish.OutputTokens, 0, func() (*http.Response, error) {
				return nil, io.ErrUnexpectedEOF
			})

			if validated.verdict != nil {
				require.True(t, validated.verdict.Valid, validated.verdict.Reason)
			}
			require.Nil(t, validated.replayed)
		})
	}
}
