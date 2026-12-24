package engine

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/modalities"
	"devshard/cmd/gateway/perf"
)

const (
	firstHostNonce  = 480
	secondHostNonce = 481

	clipTokens  = 16_453
	clipCurve   = 2_328_940_604 * time.Nanosecond
	slowPicture = 15_600 * time.Millisecond
)

var (
	shippedPolicy = EscalationPolicyFromConfig(config.Defaults().Engine)
	mediaRequest  = EscalationRequest{InputTokens: clipTokens, CarriesMedia: true}
)

func clipFixture(media modalities.Usage, first *hostScript) *raceFixture {
	fixture := newRaceFixture(shippedPolicy, 2)
	fixture.request.InputTokens = clipTokens
	fixture.request.InputTokensFromBytes = clipTokens
	fixture.request.Media = media
	fixture.host(firstHostNonce, 0, "host-0", first)
	fixture.host(secondHostNonce, 1, "host-1", &hostScript{
		receipt: true, chunks: []string{contentChunk(secondHostNonce)}, confirmed: true, finished: true,
	})
	return fixture
}

func startRace(t *testing.T, fixture *raceFixture) {
	t.Helper()
	go func() {
		if _, err := fixture.run(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	synctest.Wait()
}

func (f *raceFixture) pass(wait time.Duration) {
	f.clock.advance(wait)
	synctest.Wait()
}

func (f *raceFixture) picks() int {
	f.picker.mu.Lock()
	defer f.picker.mu.Unlock()
	return len(f.picker.profiles)
}

// Test flow:
//  1. For a host that decodes for 5.5 s and one that takes 15.6 s, start a race under the shipped settings; the host sends its receipt and then nothing.
//  2. Move the clock to the first token and assert nothing has moved the host's windows while it decoded.
//  3. Let the host answer, read the report and assert one attempt was started, it won, and it missed no deadline.
func TestAMediaRequestStartsOneAttemptWhileItsHostDecodes(t *testing.T) {
	for name, testCase := range map[string]struct {
		media      modalities.Usage
		firstToken time.Duration
	}{
		"a clip decoded in 5.5 s":  {modalities.Usage{Videos: 1}, 5_500 * time.Millisecond},
		"a picture read in 15.6 s": {modalities.Usage{Images: 1}, slowPicture},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				feed := make(chan string)
				fixture := clipFixture(testCase.media, &hostScript{receipt: true, feed: feed, confirmed: true, finished: true})
				startRace(t, fixture)

				fixture.pass(testCase.firstToken)
				if moves := len(fixture.limiter.verdicts); moves != 0 {
					t.Fatalf("window moves = %d, want none while the host decodes", moves)
				}
				feed <- contentChunk(firstHostNonce)
				close(feed)

				reported := waitForValue(t, fixture.reported, "the race's report")
				if len(reported.Attempts) != 1 || reported.Attempts[0].Terminal != TerminalWon {
					t.Fatalf("attempts = %+v, want the first host's alone, won", reported.Attempts)
				}
				if reported.Attempts[0].FirstTokenDeadlineMissed {
					t.Fatal("the host was judged late while it was still decoding")
				}
			})
		})
	}
}

// Test flow:
//  1. Start a race for a clip under the shipped settings with a host that sends its receipt and then stays silent.
//  2. Move the clock to one millisecond before the first-token ceiling and assert no second host was asked for.
//  3. Move it onto the ceiling and assert the host's windows were narrowed for the missed deadline.
//  4. Move it past the loser grace, read the report and assert the second attempt was started for the first-token deadline and won.
func TestAMediaRequestIsRescuedFromASilentHostAtTheCeiling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := clipFixture(modalities.Usage{Videos: 1}, &hostScript{receipt: true, hold: true})
		startRace(t, fixture)

		fixture.pass(shippedPolicy.FirstTokenCeiling - time.Millisecond)
		if picks := fixture.picks(); picks != 1 {
			t.Errorf("picks before the first-token deadline = %d, want the first host's alone", picks)
		}
		fixture.pass(time.Millisecond)
		if move := waitForValue(t, fixture.limiter.verdicts, "the silent host's window being judged"); move != (windowMove{participant: "host-0", verdict: limits.MissedFirstTokenDeadline}) {
			t.Errorf("window move = %+v, want host-0 to have missed its first-token deadline", move)
		}
		fixture.pass(shippedPolicy.LoserGrace)

		reported := waitForValue(t, fixture.reported, "the race's report")
		if len(reported.Attempts) != 2 || reported.WinnerNonce != secondHostNonce || reported.Attempts[1].StartReason != EscalationReasonFirstToken {
			t.Fatalf("winner %d of attempts %+v, want a rescue started for the first-token deadline", reported.WinnerNonce, reported.Attempts)
		}
	})
}

// Test flow:
//  1. Start a race for a text request of the same estimated size as the clip, whose host sends its receipt and then stays silent.
//  2. Move the clock to just before the wait the curve gives and assert no second host was asked for; move it past that wait.
//  3. Move it past the loser grace, read the report and assert the second attempt was started as a hedge.
func TestATextRequestOfTheSameSizeStillHedgesOnTheCurve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := clipFixture(modalities.Usage{}, &hostScript{receipt: true, hold: true})
		startRace(t, fixture)

		fixture.pass(clipCurve - time.Millisecond)
		if picks := fixture.picks(); picks != 1 {
			t.Errorf("picks before the hedge = %d, want the first host's alone", picks)
		}
		fixture.pass(2 * time.Millisecond)
		fixture.pass(shippedPolicy.LoserGrace)

		reported := waitForValue(t, fixture.reported, "the race's report")
		if len(reported.Attempts) != 2 || reported.Attempts[1].StartReason != EscalationReasonHedge {
			t.Fatalf("attempts = %+v, want a second one started as a hedge", reported.Attempts)
		}
	})
}

// Test flow:
//  1. For each table case's request and attempt state, arm the next escalation under the shipped settings.
//  2. Assert a text request hedges at the exact wait of the curve, alone and scaled by its fleet, while a request with media never hedges and keeps every other rung: the receipt deadline, the first-token deadline, a failed attempt, a stalled stream and a suspicious host.
func TestMediaSkipsTheHedgeAndKeepsEveryOtherRung(t *testing.T) {
	text := EscalationRequest{InputTokens: clipTokens}
	largeBody := EscalationRequest{InputTokens: clipTokens, BodyTokens: receiptTimeoutDoubleAboveTokens + 1, CarriesMedia: true}
	receipted := EscalationAttempt{ClockStart: raceStart, ReceiptTime: raceStart.Add(time.Second)}
	lateReceipt := EscalationAttempt{ClockStart: raceStart, ReceiptTime: raceStart.Add(27 * time.Second)}
	slowFleet := EscalationAttempt{ClockStart: raceStart, FleetHedgeScale: 2}
	slowHost := EscalationAttempt{ClockStart: raceStart, ReceiptTime: raceStart, FirstContentP75: 8 * time.Second}
	for name, testCase := range map[string]struct {
		attempt      EscalationAttempt
		request      EscalationRequest
		wantStage    EscalationStage
		wantDeadline time.Time
	}{
		"text without a receipt":        {dispatched(0), text, StageHedge, raceStart.Add(clipCurve)},
		"text with a receipt":           {receipted, text, StageHedge, raceStart.Add(clipCurve)},
		"text on a slow fleet":          {slowFleet, text, StageHedge, raceStart.Add(2 * clipCurve)},
		"media without a receipt":       {dispatched(0), mediaRequest, StageReceiptTimeout, raceStart.Add(5 * time.Second)},
		"media in a large body":         {dispatched(0), largeBody, StageReceiptTimeout, raceStart.Add(10 * time.Second)},
		"media on a slow fleet":         {slowFleet, mediaRequest, StageReceiptTimeout, raceStart.Add(5 * time.Second)},
		"media with a receipt":          {receipted, mediaRequest, StageFirstToken, raceStart.Add(30 * time.Second)},
		"media with a late receipt":     {lateReceipt, mediaRequest, StageFirstToken, raceStart.Add(33 * time.Second)},
		"media on a slow host":          {slowHost, mediaRequest, StageFirstToken, raceStart.Add(30 * time.Second)},
		"media after a failed attempt":  {EscalationAttempt{ClockStart: raceStart, Done: true}, mediaRequest, StageAttemptFailed, raceStart},
		"media after a stalled stream":  {EscalationAttempt{ClockStart: raceStart, Stalled: true}, mediaRequest, StageStall, raceStart},
		"media beside a suspicious one": {EscalationAttempt{ClockStart: raceStart, Suspicious: true}, mediaRequest, StageSuspicious, raceStart},
	} {
		t.Run(name, func(t *testing.T) {
			armed, ok := shippedPolicy.NextEscalation(raceStart, []EscalationAttempt{testCase.attempt}, testCase.request)
			if drift := armed.Deadline.Sub(testCase.wantDeadline).Abs(); !ok || armed.Stage != testCase.wantStage || drift > time.Microsecond {
				t.Fatalf("NextEscalation = (%q, %v, %t), want (%q, %v, true)", armed.Stage, armed.Deadline.Sub(raceStart), ok, testCase.wantStage, testCase.wantDeadline.Sub(raceStart))
			}
		})
	}
}

// Test flow:
//  1. Give a host a full history of text answers at one second, and record as many slow answers of a race with pictures.
//  2. Assert the host's first-content p75 and its pressure are what text made them, so its text requests keep their deadline and its windows their width.
//  3. Record as many equally slow answers to text and assert both move.
func TestASlowMediaAnswerTeachesNothingAboutTextLatency(t *testing.T) {
	const answers = 64
	defaults := config.Defaults()
	tracker := perf.NewTracker(config.NewHolder(&defaults), func() time.Time { return testEpoch })
	answer := func(media modalities.Usage, firstContent time.Duration) {
		attempt := AttemptOutcome{
			Participant: "host-0", Nonce: 1, Terminal: TerminalWon, Confirmed: true, NonceFinished: true, ContentSource: "delta.content", ContentChunks: 1,
			SendTime: testEpoch, FirstToken: testEpoch.Add(firstContent), FirstContent: testEpoch.Add(firstContent), Completed: testEpoch.Add(firstContent),
		}
		outcome := RaceOutcome{Model: testModel, WinnerNonce: 1, Succeeded: true, Media: media}
		for range answers {
			sample, exemption := outcome.Sample(attempt)
			if exemption != SampleRecorded || !sample.Responsive {
				t.Fatalf("Sample() = %+v, exemption %v; want a responsive sample", sample, exemption)
			}
			tracker.RecordSample(sample)
		}
	}
	answer(modalities.Usage{}, time.Second)
	textPressure := tracker.Pressure("host-0", testModel)

	answer(modalities.Usage{Images: 1}, slowPicture)

	if p75, known := tracker.FirstContentP75("host-0", testModel); !known || p75 != time.Second {
		t.Fatalf("FirstContentP75 after media = %v, %t; want the text answers' second", p75, known)
	}
	if pressure := tracker.Pressure("host-0", testModel); pressure != textPressure {
		t.Fatalf("Pressure after media = %+v, want %+v", pressure, textPressure)
	}
	answer(modalities.Usage{}, slowPicture)
	if p75, _ := tracker.FirstContentP75("host-0", testModel); p75 != slowPicture {
		t.Fatalf("FirstContentP75 after slow text = %v, want %v", p75, slowPicture)
	}
	if pressure := tracker.Pressure("host-0", testModel); pressure.FirstContent <= textPressure.FirstContent {
		t.Fatalf("Pressure after slow text = %+v, want above %+v", pressure, textPressure)
	}
}

// Test flow:
//  1. Give a host a full window each way and a latency at twice its best, on first content, on decode or on both.
//  2. Record one good answer of that host through the engine, to text or to a request with a picture, and read both windows.
//  3. Assert slow first content narrows both windows after text and neither after a picture.
//  4. Assert a picture's answer moves the windows as a text one does when first content is not slow, so slow decode still narrows them.
func TestAMediaAnswerIsNotReadAgainstTheHostsTextLatency(t *testing.T) {
	type tokenWindows struct{ input, output float64 }
	text, picture := modalities.Usage{}, modalities.Usage{Images: 1}
	quiet, slowDecode := perf.Pressure{}, perf.Pressure{Decode: 2}
	slowFirstContent, slowBoth := perf.Pressure{FirstContent: 2}, perf.Pressure{FirstContent: 2, Decode: 2}
	windowsAfter := func(media modalities.Usage, observed perf.Pressure) tokenWindows {
		windows, hosts := earnedLimiter(1000), trackedHosts()
		hosts.pressure = observed
		races := engineRecordingInto(t, windows, hosts)
		outcome := race(cleanAttempt())
		outcome.Media = media
		races.record(outcome, nil, races.admit())
		input, output := trackedWindows(t, windows)
		return tokenWindows{input, output}
	}

	if after := windowsAfter(text, slowFirstContent); after.input >= probeStartingWindow || after.output >= probeStartingWindow {
		t.Errorf("windows after text = %+v, want both narrowed below %v", after, float64(probeStartingWindow))
	}
	if after := windowsAfter(picture, slowFirstContent); after.input < probeStartingWindow || after.output < probeStartingWindow {
		t.Errorf("windows after a picture = %+v, want neither narrowed below %v", after, float64(probeStartingWindow))
	}
	for name, testCase := range map[string]struct{ observed, readAs perf.Pressure }{
		"slow first content": {slowFirstContent, quiet},
		"slow decode":        {slowDecode, slowDecode},
		"slow in both":       {slowBoth, slowDecode},
	} {
		if after, want := windowsAfter(picture, testCase.observed), windowsAfter(text, testCase.readAs); after != want {
			t.Errorf("%s: windows after a picture = %+v, want %+v", name, after, want)
		}
	}
}
