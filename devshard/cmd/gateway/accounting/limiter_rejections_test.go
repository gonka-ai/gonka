package accounting

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const (
	rejectedInputTokens = "input_tokens"
	rejectedQueueDepth  = "queue_depth"
)

func rejectionsOf(t *testing.T, epoch EpochSummary, model string) map[string]uint64 {
	t.Helper()
	for _, entry := range epoch.LimiterRejections {
		if entry.Model == model {
			return entry.Reasons
		}
	}
	t.Fatalf("epoch %d carries no limiter rejections for %s: %+v", epoch.EpochIndex, model, epoch.LimiterRejections)
	return nil
}

func rejectingBook(t *testing.T) *Book {
	t.Helper()
	book := newTestBook(t, 4)
	openModelEscrow(t, book, otherEscrow, otherModel, testEpoch, 4, 0)
	openTestEscrow(t, book, thirdEscrow, testEpoch+1, 4)
	for range 2 {
		book.RecordLimiterRejection(testEpoch, testModel, rejectedInputTokens)
	}
	book.RecordLimiterRejection(testEpoch, testModel, rejectedQueueDepth)
	book.RecordLimiterRejection(testEpoch, otherModel, rejectedInputTokens)
	book.RecordLimiterRejection(testEpoch+1, testModel, rejectedQueueDepth)
	return book
}

func assertRejections(t *testing.T, book *Book) {
	t.Helper()
	epochs := book.Epochs(QueryFilter{})
	if len(epochs) != 2 {
		t.Fatalf("Epochs() = %d summaries, want 2", len(epochs))
	}
	first := rejectionsOf(t, epochs[0], testModel)
	if first[rejectedInputTokens] != 2 || first[rejectedQueueDepth] != 1 || len(first) != 2 {
		t.Errorf("%s in epoch %d = %v, want input_tokens 2 and queue_depth 1", testModel, epochs[0].EpochIndex, first)
	}
	if other := rejectionsOf(t, epochs[0], otherModel); other[rejectedInputTokens] != 1 || len(other) != 1 {
		t.Errorf("%s in epoch %d = %v, want input_tokens 1: a model keeps its own counts", otherModel, epochs[0].EpochIndex, other)
	}
	if later := rejectionsOf(t, epochs[1], testModel); later[rejectedQueueDepth] != 1 || len(later) != 1 {
		t.Errorf("%s in epoch %d = %v, want queue_depth 1: a count stays within its epoch", testModel, epochs[1].EpochIndex, later)
	}
}

// Test flow:
//  1. Book limiter rejections for two models in one epoch and one model in the next, each epoch holding an escrow, and one in an epoch no escrow belongs to.
//  2. Read the epochs.
//  3. Assert every epoch lists its models in order with their own reasons and counts, and the epoch without an escrow is not listed.
//  4. Narrow the read to one model and assert only that model's entry remains.
func TestTheLimiterRejectionsReachTheEpochAndTheModel(t *testing.T) {
	book := rejectingBook(t)
	book.RecordLimiterRejection(testEpoch+5, testModel, rejectedInputTokens)

	assertRejections(t, book)

	narrowed := book.Epochs(QueryFilter{Model: otherModel})
	if len(narrowed) != 1 || len(narrowed[0].LimiterRejections) != 1 || narrowed[0].LimiterRejections[0].Model != otherModel {
		t.Fatalf("Epochs(model) = %+v, want the single entry of %s", narrowed, otherModel)
	}
}

// Test flow:
//  1. Build a book whose one epoch holds an escrow and book no rejection.
//  2. Serialize the epoch's summary.
//  3. Assert `limiter_rejections` is an empty list, not null.
func TestAnEpochWithoutRejectionsServesAnEmptyList(t *testing.T) {
	book := newTestBook(t, 4)

	raw, err := json.Marshal(book.Epochs(QueryFilter{})[0])
	if err != nil {
		t.Fatalf("marshalling the epoch: %v", err)
	}

	if !strings.Contains(string(raw), `"limiter_rejections":[]`) {
		t.Fatalf("epoch = %s, want limiter_rejections as an empty list", raw)
	}
}

// Test flow:
//  1. Book a rejection for epoch zero, the epoch of a snapshot taken before the chain reported one, and call the method on a nil book.
//  2. Assert the book holds no rejection and the call did not panic.
func TestARejectionWithoutAnEpochIsNotBooked(t *testing.T) {
	book := newTestBook(t, 4)

	book.RecordLimiterRejection(0, testModel, rejectedInputTokens)
	var absent *Book
	absent.RecordLimiterRejection(testEpoch, testModel, rejectedInputTokens)

	if held := book.Snapshot().LimiterRejections; len(held) != 0 {
		t.Fatalf("the book holds %+v, want nothing: a rejection with no epoch has nothing to count against", held)
	}
}

// Test flow:
//  1. Book rejections, save and reload the book.
//  2. Assert the reloaded book serves the same counts.
//  3. Book one more rejection on the reloaded book, save and reload again.
//  4. Assert the count rose by one rather than doubling: a save replaces the stored counts.
func TestTheLimiterRejectionsSurviveARestartAndAreNotDoubledBySavingAgain(t *testing.T) {
	book := rejectingBook(t)
	store := openTestStore(t)

	restored := saveAndReload(t, book, store)

	assertRejections(t, restored)
	restored.RecordLimiterRejection(testEpoch, testModel, rejectedInputTokens)
	again := saveAndReload(t, restored, store)
	if got := rejectionsOf(t, again.Epochs(QueryFilter{})[0], testModel)[rejectedInputTokens]; got != 3 {
		t.Fatalf("input_tokens after a second save = %d, want 3", got)
	}
}

// Test flow:
//  1. Book rejections for epochs 7 and 8 with escrows in both, save, then prune the epochs before 8 and reset epoch 8.
//  2. Save and reload the book.
//  3. Assert the reloaded book holds no rejection: pruning dropped the older epoch's counts, the reset dropped the newer one's, and the store lost them with the next save.
func TestPruningAndResettingAnEpochDropTheLimiterRejectionsOfItFromTheStore(t *testing.T) {
	book := rejectingBook(t)
	store := openTestStore(t)
	if err := store.Save(context.Background(), book); err != nil {
		t.Fatalf("Save(): %v", err)
	}

	book.PruneBefore(testEpoch + 1)
	if held := book.Snapshot().LimiterRejections; len(held) != 1 || held[0].EpochIndex != testEpoch+1 {
		t.Fatalf("after pruning the book holds %+v, want only the counts of epoch %d", held, testEpoch+1)
	}
	book.ResetEpoch(testEpoch + 1)
	restored := saveAndReload(t, book, store)

	if held := restored.Snapshot().LimiterRejections; len(held) != 0 {
		t.Fatalf("the reloaded book holds %+v, want nothing", held)
	}
}

// Test flow:
//  1. Build a stored rejection, a served epoch entry and a capability with every new field non-zero.
//  2. Encode each to JSON and decode it into its own type.
//  3. Assert each decodes to what was encoded, and the keys the surface documents are the ones written.
func TestTheLimiterRejectionAndCapabilityFieldsRoundTripThroughJSON(t *testing.T) {
	stored := PersistedLimiterRejection{EpochIndex: 7, Model: testModel, Reason: rejectedInputTokens, Count: 3}
	summary := EpochSummary{EpochIndex: 7, LimiterRejections: []ModelLimiterRejections{{Model: testModel, Reasons: map[string]uint64{rejectedInputTokens: 3, rejectedQueueDepth: 1}}}}
	capability := HostCapability{
		InputWindowTokens: 5, OutputWindowTokens: 6, InputWindowFloorTokens: 7, OutputWindowFloorTokens: 8,
		InflightInputTokens: 9, InflightOutputTokens: 10, PeakInflightInputTokens: 11, PeakInflightOutputTokens: 12,
	}

	for _, fixture := range []struct {
		name string
		in   any
		out  any
		keys []string
	}{
		{"stored rejection", stored, new(PersistedLimiterRejection), []string{"epoch_index", "model", "reason", "count"}},
		{"epoch summary", summary, new(EpochSummary), []string{"limiter_rejections"}},
		{"capability", capability, new(HostCapability), []string{"input_window_floor_tokens", "output_window_floor_tokens", "peak_inflight_input_tokens", "peak_inflight_output_tokens"}},
	} {
		encoded, err := json.Marshal(fixture.in)
		if err != nil {
			t.Fatalf("%s: Marshal() = %v", fixture.name, err)
		}
		if err := json.Unmarshal(encoded, fixture.out); err != nil {
			t.Fatalf("%s: Unmarshal() = %v", fixture.name, err)
		}
		if decoded := reflect.ValueOf(fixture.out).Elem().Interface(); !reflect.DeepEqual(decoded, fixture.in) {
			t.Errorf("%s decoded to %+v, want %+v", fixture.name, decoded, fixture.in)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &keys); err != nil {
			t.Fatalf("%s: keys = %v", fixture.name, err)
		}
		for _, key := range fixture.keys {
			if _, written := keys[key]; !written {
				t.Errorf("%s: JSON %s lacks the key %q", fixture.name, encoded, key)
			}
		}
	}
}

// Test flow:
//  1. Book limiter rejections for two models in one epoch and one in the next with `rejectingBook`.
//  2. Read one model's counts for the first epoch, then every model's with AllModels, then the next epoch's, an epoch with none and epoch 0.
//  3. Assert the counts are per reason and epoch, AllModels sums the models, and an epoch with none or epoch 0 gives an empty map.
func TestLimiterRejectionsForReadsOneEpochByModel(t *testing.T) {
	book := rejectingBook(t)

	one := book.LimiterRejectionsFor(testEpoch, testModel)
	all := book.LimiterRejectionsFor(testEpoch, AllModels)
	next := book.LimiterRejectionsFor(testEpoch+1, testModel)
	none := book.LimiterRejectionsFor(testEpoch+9, AllModels)
	unreported := book.LimiterRejectionsFor(0, AllModels)

	if !reflect.DeepEqual(one, map[string]uint64{rejectedInputTokens: 2, rejectedQueueDepth: 1}) {
		t.Errorf("%s in epoch %d = %v, want input_tokens 2 and queue_depth 1", testModel, testEpoch, one)
	}
	if !reflect.DeepEqual(all, map[string]uint64{rejectedInputTokens: 3, rejectedQueueDepth: 1}) {
		t.Errorf("every model in epoch %d = %v, want input_tokens 3 and queue_depth 1", testEpoch, all)
	}
	if !reflect.DeepEqual(next, map[string]uint64{rejectedQueueDepth: 1}) {
		t.Errorf("%s in epoch %d = %v, want queue_depth 1", testModel, testEpoch+1, next)
	}
	if none == nil || len(none) != 0 {
		t.Errorf("an epoch with no rejections = %v, want an empty map", none)
	}
	if unreported == nil || len(unreported) != 0 {
		t.Errorf("epoch 0 = %v, want an empty map", unreported)
	}
}

// Test flow:
//  1. Read the limiter rejections of a nil book.
//  2. Assert the answer is nil and nothing panics, so a reader can tell no ledger from a ledger with no rejections.
func TestLimiterRejectionsForOnANilBookIsNil(t *testing.T) {
	var book *Book

	if counts := book.LimiterRejectionsFor(testEpoch, AllModels); counts != nil {
		t.Fatalf("LimiterRejectionsFor() on a nil book = %v, want nil", counts)
	}
}

// Test flow:
//  1. Save a book with timed responses, then drop `accounting_limiter_rejections` as a store written by a build with the response tables and without that table.
//  2. Reopen and load the store.
//  3. Assert the response is kept and the epoch serves an empty rejection list.
//  4. Book a rejection, save and reload, and assert the rejection and the response are both served.
func TestAStoreWrittenBeforeTheLimiterRejectionsTableKeepsItsResponseAndGainsTheTable(t *testing.T) {
	path := saveStore(t, respondedBook(t))
	rewriteStore(t, path, `DROP TABLE accounting_limiter_rejections`)

	store, restored := reopenStore(t, path)

	assertResponse(t, "participant", recordOf(t, restored, participantFor(1), testModel).ResponseTiming, withFirstContent(responseOf(32000, 2, 700), 500, 1))
	if held := onlyEpoch(t, restored).LimiterRejections; len(held) != 0 {
		t.Fatalf("the upgraded store serves %+v, want no limiter rejections", held)
	}
	restored.RecordLimiterRejection(testEpoch, testModel, rejectedInputTokens)
	again := saveAndReload(t, restored, store)
	if got := rejectionsOf(t, onlyEpoch(t, again), testModel)[rejectedInputTokens]; got != 1 {
		t.Fatalf("input_tokens after the upgrade = %d, want 1", got)
	}
	assertResponse(t, "participant", recordOf(t, again, participantFor(1), testModel).ResponseTiming, withFirstContent(responseOf(32000, 2, 700), 500, 1))
}

// Test flow:
//  1. Book timed responses and a limiter rejection in one epoch of a fresh store.
//  2. Save and reload the book.
//  3. Assert the epoch serves both the response and the rejection.
func TestAFreshStoreKeepsTheResponseAndTheLimiterRejectionsOfAnEpoch(t *testing.T) {
	book := respondedBook(t)
	book.RecordLimiterRejection(testEpoch, testModel, rejectedQueueDepth)

	restored := saveAndReload(t, book, openTestStore(t))

	epoch := onlyEpoch(t, restored)
	assertResponseModel(t, responseModelOf(t, epoch, testModel), withFirstContent(responseOf(32000, 2, 700), 500, 1), `{"2274":1,"33087":1}`, [3]uint64{2274, 33087, 33087})
	if got := rejectionsOf(t, epoch, testModel)[rejectedQueueDepth]; got != 1 {
		t.Fatalf("queue_depth after a restart = %d, want 1", got)
	}
}
