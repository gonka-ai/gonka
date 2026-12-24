package engine

import (
	"context"
	"testing"
	"time"
)

// Test flow:
//  1. Script one host that writes a first chunk, holds the stream while the virtual clock advances, then writes the rest and finishes its nonce.
//  2. Run the race with a 30 s inter-chunk stall for pauses below, at and above it, and for a long pause that precedes any content.
//  3. Assert the attempt still wins, and that only a pause inside the answer reaching the stall records an unresponsive sample.
func TestAPauseInsideAFinishedAnswerCountsAgainstItsHost(t *testing.T) {
	const stall = 30 * time.Second
	cases := []struct {
		name       string
		firstChunk string
		pause      time.Duration
		responsive bool
	}{
		{name: "below the stall", firstChunk: contentEvent("a"), pause: stall - time.Millisecond, responsive: true},
		{name: "at the stall", firstChunk: contentEvent("a"), pause: stall, responsive: false},
		{name: "above the stall", firstChunk: contentEvent("a"), pause: 45 * time.Second, responsive: false},
		{name: "before the first content", firstChunk: roleEvent, pause: 45 * time.Second, responsive: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			policy := settledPolicy()
			policy.InterChunkStall = stall
			sim := newSimulator(t, policy, 1, qwenModel)
			streaming, resume := make(chan uint64, 1), make(chan struct{})
			rest := make(chan string, 2)
			rest <- contentEvent("b")
			rest <- "data: [DONE]\n\n"
			close(rest)
			sim.host(10, 0, "host-0", &hostScript{
				receipt:   true,
				chunks:    []string{testCase.firstChunk},
				streaming: streaming,
				resume:    resume,
				feed:      rest,
				confirmed: true,
				finished:  true,
			})

			failures := make(chan error, 1)
			go func() {
				_, err := sim.run(context.Background())
				failures <- err
			}()
			waitForValue(t, streaming, "the first chunk")
			sim.clock.advance(testCase.pause)
			close(resume)
			if err := waitForValue(t, failures, "the race's answer"); err != nil {
				t.Fatalf("Run() error = %v", err)
			}

			if attempt := attemptFor(t, sim.reported(t), 10); attempt.Terminal != TerminalWon {
				t.Fatalf("terminal = %v, want TerminalWon", attempt.Terminal)
			}
			sim.settleAll()
			if samples := sim.perf.recorded(); len(samples) != 1 || samples[0].Responsive != testCase.responsive {
				t.Fatalf("samples = %+v, want one sample with Responsive = %v", samples, testCase.responsive)
			}
		})
	}
}
