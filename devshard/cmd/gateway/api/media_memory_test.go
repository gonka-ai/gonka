package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/filters"
	"devshard/user"
)

const (
	pictureBytes        = 4_000_000
	audioBytes          = 6_000_000
	mostAllocatedOfBody = 5.0
	mostLiveOfBody      = 1.1
)

type weighingEngine struct {
	params          user.InferenceParams
	allocated, live uint64
}

func (e *weighingEngine) Run(_ context.Context, request engine.Request, _ io.Writer) (engine.RaceOutcome, error) {
	defer request.OnFinished()
	e.allocated = memory().TotalAlloc
	e.live = settledMemory().HeapAlloc
	e.params = request.Params.(user.InferenceParams)
	return engine.RaceOutcome{}, io.ErrUnexpectedEOF
}

func memory() (stats runtime.MemStats) {
	runtime.ReadMemStats(&stats)
	return stats
}

func settledMemory() runtime.MemStats {
	runtime.GC()
	runtime.GC()
	return memory()
}

type messageTexts struct{ seen []string }

func (m *messageTexts) Prompt(_ string, body []byte) (PromptText, bool) {
	m.seen, _ = filters.PromptText(body)
	return nil, false
}

func randomBytes(count int) string {
	random := make([]byte, count)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(random)
	return string(random)
}

func pictureQuestion(t *testing.T) string {
	t.Helper()
	var file bytes.Buffer
	require.NoError(t, png.Encode(&file, image.NewGray(image.Rect(0, 0, 224, 224))))
	file.WriteString(randomBytes(pictureBytes))
	return `{"model":"qwen","max_tokens":100,"messages":[{"role":"user","content":[{"type":"text","text":"what is it"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` +
		base64.StdEncoding.EncodeToString(file.Bytes()) + `"}}]}]}`
}

// Test flow:
//  1. Send a question about a 4 MB picture, or 6 MB of audio, twice, the first time to warm the gateway up, and measure where the race starts. The test runs alone, because the counters are the process's.
//  2. Assert what the gateway allocated on the way and what stays alive after a forced collection, both as multiples of the body; neither depends on when the collector runs.
//  3. Assert the race got the hash of the body it sends, and the context check the text of the question.
func TestAFileIsHeldOnceWhenItsRaceStarts(t *testing.T) {
	for kind, body := range map[string]string{"images": pictureQuestion(t), "audio": audioChatBody(randomBytes(audioBytes))} {
		t.Run(kind, func(t *testing.T) { fileIsHeldOnce(t, kind, body) })
	}
}

func fileIsHeldOnce(t *testing.T, knob, body string) {
	t.Helper()
	live := newHarness(t, pinContextLength(1_000_000))
	patchFilters(t, live, "qwen", `{"filters":{"`+knob+`":"allow"}}`)
	texts, scale := &messageTexts{}, &weighingEngine{}
	live.server.promptTokens, live.server.inference = texts, scale

	var before runtime.MemStats
	for range 2 {
		scale.params = user.InferenceParams{}
		before = settledMemory()
		live.request(t, http.MethodPost, "/v1/chat/completions", body, adminHeaders())
	}
	allocated := float64(scale.allocated-before.TotalAlloc) / float64(len(body))
	stillLive := (float64(scale.live) - float64(before.HeapAlloc)) / float64(len(body))
	t.Logf("allocated %.2f, live %.3f per byte of the body", allocated, stillLive)
	require.Less(t, allocated, mostAllocatedOfBody)
	require.Less(t, stillLive, mostLiveOfBody)

	want, err := devshard.CanonicalPromptHash(scale.params.Prompt)
	require.NoError(t, err)
	require.Equal(t, want, scale.params.PromptHash)
	require.Equal(t, []string{"what is it"}, texts.seen)
}
