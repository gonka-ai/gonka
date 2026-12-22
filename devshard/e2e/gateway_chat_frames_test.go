package e2e

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"gopkg.in/yaml.v3"

	"common/completionapi"
	"devshard/bridge"
	"devshard/e2e/testutil"
	"devshard/storage"
	testenvconfig "devshard/testenv/config"
	"devshard/testenv/mockchain/seed"
	"devshard/types"
)

// Test flow:
//  1. Stream and buffer responses long enough to cross the escrow's signature interval.
//  2. Check the winning attempt's verified counts, including the signed tail, for each new nonce.
//  3. Sample out all requests, then switch signing off at full sampling. Both paths must stay unsigned.
//  4. Repeat the signed checks with an escrow recovered with a different schedule.
func TestE2E_GatewayVerifiesSignedChatFrames(t *testing.T) {
	requireE2EEnabled(t)
	t.Run("default", func(t *testing.T) {
		const tokens = 63
		env, client := startGatewayEnv(t, e2eEnvOptions{hostEnvOverrides: chatFrameHosts(t, tokens)})
		requireChatFrameSchedule(t, env, client, 5, 61)
		t.Run("signed", func(t *testing.T) {
			// Receipt, first token, twelve groups of five, two tokens with [DONE], then metadata.
			checkChatFrames(t, env, client, frameExpectation{tokens: tokens, frames: 16, counts: []uint64{0, 61, 63, 63}})
			requireEveryStreamBound(t, client, env.clientURL)
		})
		t.Run("sampled_out", func(t *testing.T) {
			putSettings(t, client, env.clientURL, map[string]any{"chat_frames_enabled": true, "chat_frames_sample_percent": 0})
			checkChatFrames(t, env, client, frameExpectation{tokens: tokens})
		})
		t.Run("disabled", func(t *testing.T) {
			putSettings(t, client, env.clientURL, map[string]any{"chat_frames_enabled": false, "chat_frames_sample_percent": 100})
			checkChatFrames(t, env, client, frameExpectation{tokens: tokens})
		})
	})
	t.Run("recovered_escrow", func(t *testing.T) {
		const tokens = 13
		opts := recoveredChatFrameEscrow(t)
		opts.hostEnvOverrides = chatFrameHosts(t, tokens)
		env, client := startGatewayEnv(t, opts)
		requireChatFrameSchedule(t, env, client, 2, 11)
		// Receipt, first token, five pairs, two tokens with [DONE], then metadata.
		checkChatFrames(t, env, client, frameExpectation{tokens: tokens, frames: 9, counts: []uint64{0, 11, 13, 13}})
		requireEveryStreamBound(t, client, env.clientURL)
	})
}

// Cross a signature boundary and leave two more content events for [DONE].
func chatFrameHosts(t *testing.T, tokens int) map[int]map[string]string {
	t.Helper()
	const content = `data: {"choices":[{"index":0,"delta":{"content":"x"}}]}`
	const finish = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":%d}}`
	events := make([]string, 0, tokens+2)
	for range tokens {
		events = append(events, content)
	}
	events = append(events, fmt.Sprintf(finish, tokens), "data: [DONE]")
	body, err := json.Marshal(completionapi.SerializedStreamedResponse{Events: events})
	require.NoError(t, err)
	return testutil.HostsAnswering(e2eHostCount, string(body))
}

func requireChatFrameSchedule(t *testing.T, env *e2eEnv, client *http.Client, join, signEvery uint64) {
	t.Helper()
	state := testutil.GetJSON(t, client, env.escrowURL()+testutil.DebugStateRoute)
	config, ok := state["config"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, join, testutil.NumericField(t, config, "ChatFrameJoin"))
	require.Equal(t, signEvery, testutil.NumericField(t, config, "ChatFrameSignEvery"))
}

// An unsigned request still carries transport frames. Only the signed schedule
// determines the number of frames for these short stub responses.
type frameExpectation struct {
	tokens int
	frames uint64
	counts []uint64
}

func checkChatFrames(t *testing.T, env *e2eEnv, client *http.Client, want frameExpectation) {
	t.Helper()
	for _, mode := range []string{"streaming", "buffered"} {
		t.Run(mode, func(t *testing.T) {
			before := gatewaySessionNonce(t, client, env.clientURL)
			answer := chatFrameCompletion(t, client, env.clientURL, mode == "streaming")
			require.Equal(t, strings.Repeat("x", want.tokens), answer)
			got := winningChatFrames(t, env, before)
			require.Positive(t, got.Frames)
			require.NotNil(t, got.Signed, "the gateway must report a signed count even when it is zero")
			require.Equal(t, uint64(len(want.counts)), *got.Signed, "nonce %d", got.Nonce)
			require.Equal(t, want.counts, got.Counts, "nonce %d", got.Nonce)
			if want.frames > 0 {
				require.Equal(t, want.frames, got.Frames, "frame join at nonce %d", got.Nonce)
			}
		})
	}
	require.Empty(t, gatewayLogLines(t, env, `"msg":"chat_frame_signature_invalid"`))
	require.Empty(t, gatewayLogLines(t, env, `"msg":"chat_frame_token_count"`))
	require.Empty(t, gatewayLogLines(t, env, `"msg":"done_without_finish"`))
}

func chatFrameCompletion(t *testing.T, client *http.Client, url string, stream bool) string {
	t.Helper()
	body := testutil.ChatCompletionBody(t.Name(), stream)
	body["max_tokens"] = 128
	if !stream {
		resp := testutil.PostJSONRaw(t, client, url+"/v1/chat/completions", body, testutil.AdminAPIKey)
		require.Equal(t, http.StatusOK, resp.StatusCode, "completion: %s", resp.Body)
		require.Contains(t, resp.ContentType, "application/json")
		choice := chatFrameChoice(t, resp.Body)
		require.NotNil(t, choice.Message)
		require.Equal(t, "stop", choice.FinishReason)
		return choice.Message.Content
	}
	resp := testutil.SendStreamingBody(t, client, url, body)
	require.Contains(t, resp.ContentType, "text/event-stream")
	require.NotEmpty(t, resp.Events)
	require.Equal(t, "[DONE]", resp.Events[len(resp.Events)-1])
	testutil.RequireNoEngineBookkeeping(t, resp)
	var answer strings.Builder
	for _, event := range resp.Events[:len(resp.Events)-1] {
		choice := chatFrameChoice(t, event)
		if choice.Delta != nil && choice.Delta.Content != nil {
			answer.WriteString(*choice.Delta.Content)
		}
	}
	return answer.String()
}

// The executor sets id to devshard-<escrow>-<inference>. Check the protocol fields
// themselves so the public completion ID does not look like a leaked envelope.
func chatFrameChoice(t *testing.T, body string) completionapi.Choice {
	t.Helper()
	for _, key := range []string{`"devshard_receipt"`, `"devshard_meta"`, `"signature"`, `"nonce"`, `"state_root"`} {
		require.NotContains(t, body, key)
	}
	var response completionapi.Response
	require.NoError(t, json.Unmarshal([]byte(body), &response))
	require.Len(t, response.Choices, 1)
	return response.Choices[0]
}

type chatFrameAttempt struct {
	Message  string   `json:"msg"`
	Escrow   string   `json:"escrow"`
	Nonce    uint64   `json:"nonce"`
	Terminal string   `json:"terminal"`
	Frames   uint64   `json:"chat_frames"`
	Signed   *uint64  `json:"chat_frames_signed"`
	Counts   []uint64 `json:"chat_frame_token_counts"`
}

// Ignore warm-up, earlier requests and losing attempts. The journal can lag the HTTP response.
func winningChatFrames(t *testing.T, env *e2eEnv, previous uint64) chatFrameAttempt {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		lines := gatewayLogLines(t, env, "attempt finished")
		for _, line := range lines {
			start := strings.IndexByte(line, '{')
			if start < 0 {
				continue
			}
			var entry chatFrameAttempt
			if json.Unmarshal([]byte(line[start:]), &entry) == nil &&
				entry.Message == "attempt finished" && entry.Terminal == "won" &&
				entry.Escrow == defaultEscrowID && entry.Nonce > previous {
				return entry
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no winning attempt after nonce %d: %q", previous, lines)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

//go:embed mock-chain-config.yaml
var chatFrameSeed []byte

// The mock chain's query row does not carry the two schedule fields yet. Recover a
// session with them frozen at bind time and give all three hosts the same schedule.
func recoveredChatFrameEscrow(t *testing.T) e2eEnvOptions {
	t.Helper()
	var config testenvconfig.File
	require.NoError(t, yaml.Unmarshal(chatFrameSeed, &config))
	chain, err := seed.FromFile(&config)
	require.NoError(t, err)
	info, err := bridge.EscrowInfoFromQuery(1, chain.GetEscrow(1))
	require.NoError(t, err)
	info.ChatFrameJoin, info.ChatFrameSignEvery = 2, 11
	group, err := bridge.BuildGroupFromEscrow(info)
	require.NoError(t, err)
	dir := t.TempDir()
	db, err := storage.NewSQLite(dir)
	require.NoError(t, err)
	err = db.CreateSession(storage.CreateSessionParams{
		EscrowID:       info.EscrowID,
		EpochID:        info.EpochID,
		Version:        types.DefaultStateRootVersion,
		CreatorAddr:    info.CreatorAddress,
		InitialBalance: info.Amount,
		Config:         bridge.SessionConfigAtBind(len(group), info),
		Group:          group,
	})
	require.NoError(t, db.Close())
	require.NoError(t, err)
	const root = "/gateway-seed"
	opts := e2eEnvOptions{
		gatewayEnvOverrides: map[string]string{"DEVSHARD_STORAGE_DIR": root},
		hostEnv:             map[string]string{"DEVSHARD_CHAT_FRAME_JOIN": "2", "DEVSHARD_CHAT_FRAME_SIGN_EVERY": "11"},
	}
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, file := range files {
		opts.gatewayFiles = append(opts.gatewayFiles, testcontainers.ContainerFile{
			HostFilePath:      filepath.Join(dir, file.Name()),
			ContainerFilePath: root + "/escrow-" + defaultEscrowID + "/" + file.Name(),
			FileMode:          0o644,
		})
	}
	return opts
}
