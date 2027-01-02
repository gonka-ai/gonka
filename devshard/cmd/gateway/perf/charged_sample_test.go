package perf

import (
	"testing"
	"time"
)

const chargedHost, chargedModel = "gonka1stalled", "model-a"

// Test flow:
//  1. Record stalled hosts as the race does, a live failure followed by the same attempt's charged finish, up to one short of the threshold.
//  2. Assert the charged finishes left the failure run intact, so the next live failure ejects the host.
//  3. Assert a charged finish still records its latency.
func TestAChargedFinishKeepsTheFailureRun(t *testing.T) {
	now := testEpoch
	tracker := newTestTracker(noCap(testPerf()), func() time.Time { return now })
	charged := Sample{ParticipantKey: chargedHost, Model: chargedModel, Responsive: true, Charged: true, FirstContent: time.Second}

	for range latencyWindowMinimum {
		tracker.RecordSample(charged)
	}
	if observed, known := tracker.FirstContentP75(chargedHost, chargedModel); !known || observed != time.Second {
		t.Fatalf("FirstContentP75 = %v/%t, want 1s from charged finishes", observed, known)
	}
	for range testPerf().ConsecutiveFailThreshold {
		failAllConsecutive(tracker, chargedHost, chargedModel, 1)
		tracker.RecordSample(charged)
	}

	if !tracker.Ejected(chargedHost, chargedModel) {
		t.Fatal("Ejected = false, want the failure run to survive the charged finishes")
	}
}

// Test flow:
//  1. Eject a host with live failures and let the ejection lapse.
//  2. Record a charged finish and assert it does not eject the host again.
//  3. Record one genuine success, then failures one short of the threshold, and assert the run was cleared.
func TestAChargedFinishAfterALapseEjectsNobodyAgain(t *testing.T) {
	now := testEpoch
	tracker := newTestTracker(noCap(testPerf()), func() time.Time { return now })
	threshold := testPerf().ConsecutiveFailThreshold
	failAllConsecutive(tracker, chargedHost, chargedModel, threshold)
	now = now.Add(time.Duration(testPerf().EjectionBaseSeconds+1) * time.Second)

	tracker.RecordSample(Sample{ParticipantKey: chargedHost, Model: chargedModel, Charged: true})
	if tracker.Ejected(chargedHost, chargedModel) {
		t.Fatal("Ejected = true after a charged finish, which carries no new evidence")
	}

	now = now.Add(24 * time.Hour)
	tracker.RecordSample(Sample{ParticipantKey: chargedHost, Model: chargedModel, Responsive: true})
	failAllConsecutive(tracker, chargedHost, chargedModel, threshold-1)
	if tracker.Ejected(chargedHost, chargedModel) {
		t.Fatal("Ejected = true, want the genuine success to have cleared the run")
	}
}
