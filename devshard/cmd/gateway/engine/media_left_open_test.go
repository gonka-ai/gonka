package engine

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/modalities"
	"devshard/cmd/gateway/perf"
)

func emptyLeftOpen() *hostScript { return &hostScript{receipt: true} }

// Test flow:
//  1. Start two hosts behind the real participant limiter and the real health tracker, and run as many races as open a cut-off in which both hosts sign a receipt, send nothing and leave their nonces open: once with media, once with text.
//  2. Assert the races with media left both hosts available, in rotation and with the windows they started with, and the races with text cut both hosts off.
//  3. After the races with media, run a text race and assert it is served.
func TestOnlyTextCutsAHostOffForEmptyAnswersLeftOpen(t *testing.T) {
	hosts := []string{"host-a", "host-b"}
	for name, testCase := range map[string]struct {
		run           func(*simulator) (RaceOutcome, error)
		wantAvailable bool
	}{
		"media": {run: (*simulator).runWithMedia, wantAvailable: true},
		"text":  {run: func(sim *simulator) (RaceOutcome, error) { return sim.run(context.Background()) }},
	} {
		t.Run(name, func(t *testing.T) {
			settings := config.Defaults()
			sim := newSimulator(t, speculativePolicy(2), len(hosts), qwenModel)
			limiter := limits.NewParticipantLimiter(limits.ParticipantConfigFromLimits(settings.Limits), sim.clock.Now)
			sim.windows.limiter = limiter
			sim.perf.health = perf.NewTracker(config.NewHolder(&settings), sim.clock.Now)
			nonce := uint64(10)
			for range settings.Limits.HostCutoff.AfterFailures {
				for index, host := range hosts {
					sim.host(nonce, index, host, emptyLeftOpen())
					nonce++
				}
				_, err := testCase.run(sim)
				require.ErrorIs(t, err, ErrEmptyStream)
				require.Len(t, sim.reported(t).Attempts, len(hosts))
			}

			for _, host := range hosts {
				require.Equal(t, testCase.wantAvailable, limiter.Available(host, qwenModel), "%s available", host)
				require.False(t, sim.perf.health.Ejected(host, qwenModel), "%s ejected", host)
			}
			if !testCase.wantAvailable {
				return
			}
			require.Empty(t, sim.windows.recorded())
			for index, host := range hosts {
				sim.host(nonce, index, host, &hostScript{receipt: true, chunks: []string{contentEvent("5")}, confirmed: true, finished: true})
				nonce++
			}
			outcome, err := sim.run(context.Background())
			require.NoError(t, err)
			require.True(t, outcome.Succeeded)
		})
	}
}

// Test flow:
//  1. Build races with media, and one with text, in which one host ended each way the table names, alone or beside a host that served.
//  2. Assert an empty answer over media that left its nonce open moves no window and gives no health sample, whether or not another host served.
//  3. Assert every other end is judged as before: the same end over text, an empty answer that closed its nonce, a transport fault, and a good answer.
func TestAnEmptyAnswerOverMediaLeftOpenIsNotJudged(t *testing.T) {
	media := modalities.Usage{AudioClips: 1}
	ended := func(terminal Terminal, nonceFinished bool) AttemptOutcome {
		attempt := failedAttempt(terminal)
		attempt.Participant, attempt.Nonce, attempt.NonceFinished = "judged-host", 10, nonceFinished
		return attempt
	}
	served := cleanAttempt()
	served.Participant, served.Nonce = "serving-host", 11
	for name, testCase := range map[string]struct {
		media        modalities.Usage
		attempts     []AttemptOutcome
		wantVerdict  limits.Verdict
		wantRecorded bool
		wantSample   SampleExemption
	}{
		"media left open, nobody served":  {media: media, attempts: []AttemptOutcome{ended(TerminalEmptyStream, false)}, wantVerdict: limits.ModelOutcome, wantSample: ExemptEmptyStreamNoWinner},
		"media left open, another served": {media: media, attempts: []AttemptOutcome{ended(TerminalEmptyStream, false), served}, wantVerdict: limits.ModelOutcome, wantSample: ExemptMediaLeftOpen},
		"text left open, another served":  {attempts: []AttemptOutcome{ended(TerminalEmptyStream, false), served}, wantVerdict: limits.EmptyAnswerLeftOpen, wantRecorded: true, wantSample: SampleRecorded},
		"media closed, another served":    {media: media, attempts: []AttemptOutcome{ended(TerminalEmptyStream, true), served}, wantVerdict: limits.EmptyAnswer, wantRecorded: true, wantSample: SampleRecorded},
		"media, transport fault":          {media: media, attempts: []AttemptOutcome{ended(TerminalDialFailure, false)}, wantVerdict: limits.TransportFault, wantRecorded: true, wantSample: SampleRecorded},
		"media answered well":             {media: media, attempts: []AttemptOutcome{served}, wantVerdict: limits.Success, wantRecorded: true, wantSample: SampleRecorded},
	} {
		t.Run(name, func(t *testing.T) {
			outcome := RaceOutcome{Model: testModel, Media: testCase.media, Attempts: testCase.attempts}
			if last := testCase.attempts[len(testCase.attempts)-1]; last.Participant == served.Participant {
				outcome.WinnerNonce, outcome.Succeeded = last.Nonce, true
			}

			verdict, recorded := outcome.Verdict(outcome.Attempts[0])
			_, exemption := outcome.Sample(outcome.Attempts[0])

			require.Equal(t, testCase.wantVerdict, verdict)
			require.Equal(t, testCase.wantRecorded, recorded)
			require.Equal(t, testCase.wantSample, exemption)
		})
	}
}
