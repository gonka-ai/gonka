package engine

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/transport"
	"devshard/user"
)

type servedStreamResponse struct {
	fakeResponse
	facts         user.ServedStreamFacts
	decision      user.UsageChallengeDecision
	bindings      int
	transportTail string
}

func (r *servedStreamResponse) ReceivedStreamTail() []byte { return []byte(r.transportTail) }

func (r *servedStreamResponse) BindServedStream(facts user.ServedStreamFacts, decision user.UsageChallengeDecision) {
	r.facts, r.decision = facts, decision
	r.bindings++
}

func TestAttemptMeasuresChoiceZeroWithoutChangingHostScoring(t *testing.T) {
	for _, tc := range []struct {
		name          string
		body          string
		transportTail string
		err           error
		empty         bool
		chunks        int64
	}{
		{name: "second choice is zero", body: "data: {\"choices\":[{\"index\":1},{\"index\":0,\"delta\":{\"content\":\"answer\"}}]}\n", chunks: 1},
		{name: "only another choice has content", body: "data: {\"choices\":[{\"index\":1,\"delta\":{\"content\":\"answer\"}},{\"index\":0}]}\n", empty: true, chunks: 1},
		{name: "fallback preserves index and renders message", body: "data: {\"choices\":[{\"index\":1},{\"index\":0,\"message\":{\"content\":\"answer\"}}],\"usage\":false}\n", chunks: 1},
		{name: "broken usage and logprobs do not hide an empty answer", body: "data: {\"choices\":[{\"index\":0,\"logprobs\":7}],\"usage\":false}\n", empty: true},
		{name: "an unreadable event does not prove an empty answer", body: "data: {\"choices\":[{\"index\":0},\n"},
		{name: "readable transport tail", body: `data: {"choices":[{"index":0,"delta":{"content":"answer"}}]}`, err: io.ErrUnexpectedEOF},
		{name: "truncated transport tail", body: `data: {"choices":[{"index":0,"delta":`, err: io.ErrUnexpectedEOF},
		{name: "readable tail held by transport", transportTail: `data: {"choices":[{"index":1,"delta":{"content":"answer"}},{"index":0}]}`, err: io.ErrUnexpectedEOF, empty: true},
		{name: "truncated tail held by transport", transportTail: `data: {"choices":[{"index":0,"delta":`, err: io.ErrUnexpectedEOF},
		{name: "overall transport limit left the rest unread", err: transport.ErrSSEStreamTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := &servedStreamResponse{transportTail: tc.transportTail}
			dispatch := &fakeDispatcher{receipt: true, chunks: []string{tc.body}, response: reply, err: tc.err}
			fixture := newAttemptFixture(dispatch, &fakeClassifier{})
			fixture.spec.Classifier = newTestClassifier(false, nil)
			runAttempt(context.Background(), fixture.spec)
			outcome := doneEvent(t, fixture.drain()).Outcome

			require.Equal(t, tc.chunks, outcome.ContentChunks)
			require.Equal(t, tc.body, fixture.sink.String())
			require.Equal(t, 1, reply.bindings)
			require.Equal(t, tc.empty, reply.facts.Empty)
			require.Equal(t, user.UsageChallengeEligible, reply.decision)
		})
	}
}

func TestLooseSSEDecodePreservesReorderedChoiceIndices(t *testing.T) {
	for _, tc := range []struct {
		name    string
		choices string
		primary bool
	}{
		{name: "only choice one rendered", choices: `[{"index":1,"message":{"content":"answer"}},{"index":0}]`},
		{name: "choice zero rendered after choice one", choices: `[{"index":1},{"index":0,"message":{"content":"answer"}}]`, primary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A wrongly typed usage forces the fallback without changing either choice index.
			body := []byte(`data: {"choices":` + tc.choices + `,"usage":false}` + "\n")
			scan := scanChunk(body, false)
			require.Equal(t, "message.content", scan.ContentSource)
			require.Equal(t, tc.primary, scan.ChoiceZeroContent)
			require.False(t, scan.Unmeasured)
			require.True(t, scanChunk(body, true).Unmeasured)
		})
	}
}

func TestAttemptDecidesAfterRaceReportCloses(t *testing.T) {
	t.Setenv("DEVSHARD_POC_REQUEST_MODE", "off")
	for _, tc := range []struct {
		name    string
		receipt bool
		phase   bool
		want    user.UsageChallengeDecision
	}{
		{name: "cancelled before receipt", want: user.UsageChallengeNoReceipt},
		{name: "PoC interrupted response", receipt: true, phase: true, want: user.UsageChallengePhaseAborted},
		{name: "late Finish can still be matched", receipt: true, want: user.UsageChallengeEligible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := &servedStreamResponse{}
			dispatch := &fakeDispatcher{receipt: tc.receipt, response: reply, err: context.Canceled}
			fixture := newAttemptFixture(dispatch, &fakeClassifier{})
			fixture.spec.Classifier = newTestClassifier(false, nil)
			phaseReads := 0
			fixture.spec.PoCGenerating = func() bool {
				phaseReads++
				return phaseReads > 1 && tc.phase
			}
			reported := make(chan struct{})
			close(reported)
			fixture.spec.Reported, fixture.spec.Events = reported, make(chan AttemptEvent)
			runAttempt(context.Background(), fixture.spec)
			require.Equal(t, 1, reply.bindings)
			require.Equal(t, tc.want, reply.decision)
		})
	}
}

func TestAttemptBindingKeepsTheWorkingErrorMissProof(t *testing.T) {
	body := "data: {\"error\":{\"message\":\"broken\",\"type\":\"server_error\"}}\n\ndata: [DONE]\n\n"
	reply := &servedStreamResponse{}
	dispatch := &fakeDispatcher{receipt: true, chunks: []string{body}, response: reply}
	fixture := newAttemptFixture(dispatch, &fakeClassifier{})
	fixture.spec.Classifier = newTestClassifier(false, nil)
	runAttempt(context.Background(), fixture.spec)
	outcome := doneEvent(t, fixture.drain()).Outcome
	steps := (RaceOutcome{Attempts: []AttemptOutcome{*outcome}}).TimeoutPlan()
	require.Len(t, steps, 1)
	require.Equal(t, SettleByMissClaim, steps[0].Kind)
	require.True(t, reply.facts.ProvesExecutorError)
	require.Equal(t, user.UsageChallengeEligible, reply.decision)
}

type responseLossDispatcher struct {
	*fakeDispatcher
	nonce    uint64
	facts    user.ServedStreamFacts
	decision user.UsageChallengeDecision
}

func (d *responseLossDispatcher) BindAttemptStream(nonce uint64, facts user.ServedStreamFacts, decision user.UsageChallengeDecision) {
	d.nonce, d.facts, d.decision = nonce, facts, decision
}

func TestAttemptWithReceiptAndNoReplyCanMatchALateFinish(t *testing.T) {
	dispatch := &fakeDispatcher{
		receipt: true, chunks: []string{`data: {"choices":[{"index":0,"delta":{"content":"answer"}}]}`},
		err: io.ErrUnexpectedEOF,
	}
	fixture := newAttemptFixture(dispatch, &fakeClassifier{})
	fixture.spec.Classifier = newTestClassifier(false, nil)
	target := &responseLossDispatcher{fakeDispatcher: dispatch}
	fixture.spec.Dispatch = target
	runAttempt(context.Background(), fixture.spec)

	require.Equal(t, fixture.spec.Nonce.Nonce(), target.nonce)
	require.Empty(t, target.facts.Hashes)
	require.False(t, target.facts.Empty)
	require.Equal(t, user.UsageChallengeEligible, target.decision)
}
