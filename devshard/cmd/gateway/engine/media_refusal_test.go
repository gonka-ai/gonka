package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/modalities"
)

const (
	vllmNoImagesMessage       = "At most 0 image(s) may be provided in one prompt."
	vllmNoVideosMessage       = "At most 0 video(s) may be provided in one prompt. Set `--limit-mm-per-prompt` to increase this limit."
	vllmNoAudioMessage        = "At most 0 audio(s) may be provided in one prompt."
	vllmNoVisionChunksMessage = "At most 0 vision_chunk(s) may be provided in one prompt."
	vllmTextOnlyModelMessage  = "moonshotai/Kimi-K2.6 is not a multimodal model"
	vllmTooManyImagesMessage  = "At most 4 image(s) may be provided in one prompt. Set `--limit-mm-per-prompt` to increase this limit."
	vllmBrokenImageMessage    = "Failed to load image: cannot identify image file"
	vllmOversizedImageMessage = "The decoder prompt contains a(n) image item with 20000 embedding tokens, which exceeds the pre-allocated encoder cache size 16384. Please reduce the input size or increase the encoder cache size by setting --limit-mm-per-prompt at startup."
)

func badRequest(message string) string {
	return `{"error":{"code":400,"message":"` + message + `","type":"BadRequestError"}}`
}

func refusingHost(message string) *hostScript {
	return &hostScript{receipt: true, chunks: []string{"data: " + badRequest(message) + "\n\n"}, confirmed: true, finished: true}
}

func (s *simulator) runWithMedia() (RaceOutcome, error) {
	request := s.profile()
	request.Media = modalities.Usage{Images: 1}
	request.InputTokensSource = filters.InputTokensMediaEstimate
	return s.engine.Run(context.Background(), request, s.client)
}

func (s *simulator) picks() int {
	s.picker.mu.Lock()
	defer s.picker.mu.Unlock()
	return len(s.picker.profiles)
}

// Test flow:
//  1. For each wording vLLM refuses media with, script the first of two hosts to answer a request with media with that 400 and to finish its nonce.
//  2. Run the race and assert the second host's answer won.
//  3. Assert the refusing host was excluded from the second pick, had the refusal recorded once and had no miss claimed against it.
func TestAHostThatTakesNoMediaIsPassedOverForOneThatDoes(t *testing.T) {
	for name, message := range map[string]string{
		"images": vllmNoImagesMessage, "videos": vllmNoVideosMessage, "audio": vllmNoAudioMessage,
		"unified vision chunks": vllmNoVisionChunksMessage, "a text-only model": vllmTextOnlyModelMessage,
	} {
		t.Run(name, func(t *testing.T) {
			sim := newSimulator(t, speculativePolicy(2), 2, qwenModel)
			sim.host(10, 0, "text-host", refusingHost(message))
			sim.host(11, 1, "vision-host", &hostScript{receipt: true, chunks: []string{contentEvent("a cat")}, confirmed: true, finished: true})

			outcome, err := sim.runWithMedia()

			require.NoError(t, err)
			require.Equal(t, uint64(11), outcome.WinnerNonce)
			refused := attemptFor(t, sim.reported(t), 10)
			require.Equal(t, TerminalCapabilityRefused, refused.Terminal)
			require.False(t, refused.claimsMiss(), "an honest host is not charged for media it never offered")
			require.Equal(t, []string{"text-host"}, sim.picker.profiles[1].Exclude)
			require.Equal(t, []string{"text-host"}, sim.perf.mediaCalls)
		})
	}
}

// Test flow:
//  1. Script every host of the race to refuse media, once in a group the race can ask whole and once in a larger one it stops asking at its attempt limit.
//  2. Run the race with media.
//  3. Assert both hosts were asked and the client gets the hosts' own refusal in both groups.
func TestTheClientGetsTheRefusalWhenEveryHostAskedTakesNoMedia(t *testing.T) {
	for name, groupSize := range map[string]int{"the whole group": 2, "a group past the attempt limit": 5} {
		t.Run(name, func(t *testing.T) {
			policy := speculativePolicy(2)
			policy.MaxStartedAttempts = 2
			sim := newSimulator(t, policy, groupSize, qwenModel)
			sim.host(10, 0, "host-0", refusingHost(vllmNoImagesMessage))
			sim.host(11, 1, "host-1", refusingHost(vllmNoImagesMessage))

			_, err := sim.runWithMedia()

			var hostErr *HostApplicationError
			require.True(t, errors.As(err, &hostErr), "error = %v, want the hosts' refusal", err)
			require.Equal(t, badRequest(vllmNoImagesMessage), hostErr.Payload)
			require.Equal(t, 2, sim.picks())
		})
	}
}

// Test flow:
//  1. Script the first of two hosts to refuse media, and the second to take it and then fail: a dropped connection, a server error.
//  2. Run the race with media.
//  3. Assert the client gets the second host's failure or the race's own, never the refusal: a host that takes media may serve the next try.
func TestOneHostsRefusalOfMediaDoesNotSpeakForAHostThatFailed(t *testing.T) {
	for name, failing := range map[string]*hostScript{
		"a dropped connection": {receipt: true, err: errors.New("connection reset by peer")},
		"a server error":       {receipt: true, chunks: []string{`data: {"error":{"code":500,"message":"boom","type":"InternalServerError"}}` + "\n\n"}, confirmed: true, finished: true},
	} {
		t.Run(name, func(t *testing.T) {
			sim := newSimulator(t, speculativePolicy(2), 2, qwenModel)
			sim.host(10, 0, "text-host", refusingHost(vllmNoImagesMessage))
			sim.host(11, 1, "vision-host", failing)

			_, err := sim.runWithMedia()

			require.Error(t, err)
			require.NotContains(t, err.Error(), vllmNoImagesMessage)
			require.Equal(t, 2, sim.picks())
		})
	}
}

// Test flow:
//  1. Script the first of two hosts to refuse a request with media for the files themselves: a broken image, one past the encoder cache, more images than it takes.
//  2. Run the race.
//  3. Assert the client gets that 400 after one pick and nothing was recorded against the host.
func TestARefusalOfTheFilesThemselvesStaysFinal(t *testing.T) {
	for name, message := range map[string]string{
		"a broken image": vllmBrokenImageMessage, "an oversized image": vllmOversizedImageMessage, "too many images": vllmTooManyImagesMessage,
	} {
		t.Run(name, func(t *testing.T) {
			sim := newSimulator(t, speculativePolicy(2), 2, qwenModel)
			sim.host(10, 0, "host-0", refusingHost(message))
			sim.host(11, 1, "host-1", &hostScript{receipt: true, chunks: []string{contentEvent("a cat")}, confirmed: true, finished: true})

			_, err := sim.runWithMedia()

			var hostErr *HostApplicationError
			require.True(t, errors.As(err, &hostErr), "error = %v, want the host's rejection", err)
			require.Equal(t, badRequest(message), hostErr.Payload)
			require.Equal(t, 1, sim.picks())
			require.Empty(t, sim.perf.mediaCalls)
		})
	}
}

// Test flow:
//  1. Script a host to answer a request of text alone with the refusal of media, and a second host to serve it.
//  2. Run the race.
//  3. Assert nothing was recorded against the first host: a request without media says nothing about what it takes.
func TestAMediaRefusalOfATextRequestIsNotRemembered(t *testing.T) {
	sim := newSimulator(t, speculativePolicy(2), 2, qwenModel)
	sim.host(10, 0, "host-0", refusingHost(vllmNoImagesMessage))
	sim.host(11, 1, "host-1", &hostScript{receipt: true, chunks: []string{contentEvent("hi")}, confirmed: true, finished: true})

	_, _ = sim.run(context.Background())

	sim.reported(t)
	require.Empty(t, sim.perf.mediaCalls)
}
