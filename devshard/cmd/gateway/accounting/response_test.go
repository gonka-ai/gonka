package accounting

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"devshard/cmd/gateway/engine"
)

func responseModelOf(t *testing.T, epoch EpochSummary, model string) ModelResponse {
	t.Helper()
	for _, entry := range epoch.ResponseByModel {
		if entry.Model == model {
			return entry
		}
	}
	t.Fatalf("epoch %d carries no response for %s: %+v", epoch.EpochIndex, model, epoch.ResponseByModel)
	return ModelResponse{}
}

func assertResponse(t *testing.T, level string, timing ResponseTiming, total, attempts, tokens uint64) {
	t.Helper()
	want := ResponseTiming{ResponseMillisecondsTotal: total, ResponseAttempts: attempts, ResponseOutputTokens: tokens}
	if timing != want {
		t.Fatalf("%s response = %+v, want %+v", level, timing, want)
	}
}

func assertResponseModel(t *testing.T, entry ModelResponse, timing ResponseTiming, buckets string, percentiles [3]uint64) {
	t.Helper()
	assertResponse(t, entry.Model, entry.ResponseTiming, timing.ResponseMillisecondsTotal, timing.ResponseAttempts, timing.ResponseOutputTokens)
	if got := mustJSON(t, entry.ResponseBuckets); got != buckets {
		t.Fatalf("%s response_buckets = %s, want %s", entry.Model, got, buckets)
	}
	got := [3]uint64{entry.ResponseP50Milliseconds, entry.ResponseP95Milliseconds, entry.ResponseP99Milliseconds}
	if got != percentiles {
		t.Fatalf("%s response p50/p95/p99 = %v ms, want %v", entry.Model, got, percentiles)
	}
}

func responseOf(total, attempts, tokens uint64) ResponseTiming {
	return ResponseTiming{ResponseMillisecondsTotal: total, ResponseAttempts: attempts, ResponseOutputTokens: tokens}
}

func respondedBook(t *testing.T) *Book {
	t.Helper()
	book := newTestBook(t, 4)
	recordOn(t, book, testEscrow,
		Attempt{Nonce: 5, ResponseDuration: 2 * time.Second, OutputTokens: 100},
		Attempt{Nonce: 9, ResponseDuration: 30 * time.Second, OutputTokens: 600},
		Attempt{Nonce: 6, OutputTokens: 50},
		Attempt{Nonce: 13, FirstContentDelay: 300 * time.Millisecond},
	)
	return book
}

// Test flow:
//  1. Record two finished attempts on slot 1 lasting 2 s with 100 tokens and 30 s with 600 tokens, and one attempt on slot 2 with 50 tokens and no duration.
//  2. Assert slot 1's participant record and the epoch summary carry 32000 ms over 2 attempts and 700 tokens, and slot 2's record carries none of the three fields while still counting its 50 output tokens.
//  3. Assert the epoch's entry for the model carries the same sums, the 2274 ms and 33087 ms buckets, p50 2274, p95 33087 and p99 33087.
func TestTheResponseReachesTheParticipantTheEpochAndTheModel(t *testing.T) {
	book := respondedBook(t)

	assertResponse(t, "slot 1", recordOf(t, book, participantFor(1), testModel).ResponseTiming, 32000, 2, 700)
	untimed := recordOf(t, book, participantFor(2), testModel)
	assertResponse(t, "slot 2", untimed.ResponseTiming, 0, 0, 0)
	if untimed.OutputTokens != 50 {
		t.Fatalf("slot 2 output_tokens = %d, want the 50 its untimed attempt produced", untimed.OutputTokens)
	}
	epoch := onlyEpoch(t, book)
	assertResponse(t, "epoch", epoch.ResponseTiming, 32000, 2, 700)
	assertResponseModel(t, responseModelOf(t, epoch, testModel), responseOf(32000, 2, 700),
		`{"2274":1,"33087":1}`, [3]uint64{2274, 33087, 33087})
}

// Test flow:
//  1. Record one attempt with a duration and tokens, one with tokens and no duration, and one with neither.
//  2. Assert the response fields count the first attempt only.
//  3. Assert the participant's output_tokens still counts the attempt that had no duration.
func TestAnAttemptWithoutADurationContributesToNoneOfTheThreeFields(t *testing.T) {
	book := newTestBook(t, 4)
	recordOn(t, book, testEscrow,
		Attempt{Nonce: 5, ResponseDuration: time.Second, OutputTokens: 40},
		Attempt{Nonce: 9, OutputTokens: 60},
		Attempt{Nonce: 17},
	)

	record := recordOf(t, book, participantFor(1), testModel)

	assertResponse(t, "participant", record.ResponseTiming, 1000, 1, 40)
	if record.OutputTokens != 100 {
		t.Fatalf("participant output_tokens = %d, want 100 including the attempt with no duration", record.OutputTokens)
	}
	assertResponseModel(t, responseModelOf(t, onlyEpoch(t, book), testModel), responseOf(1000, 1, 40), `{"1164":1}`, [3]uint64{1164, 1164, 1164})
}

// Test flow:
//  1. Record one attempt with a 1 s duration and 40 tokens.
//  2. Record an attempt with a 3 s duration and no token count, and one with a 3 s duration and a negative token count.
//  3. Assert the participant and the model still carry 1000 ms over 1 attempt and 40 tokens in one bucket.
//  4. Record the 3 s attempt again with 20 tokens and assert it is then timed, so a skipped report does not mark the attempt as timed.
func TestAnAttemptWithADurationAndNoReportedTokensContributesToNoneOfTheThreeFields(t *testing.T) {
	book := newTestBook(t, 4)
	recordOn(t, book, testEscrow, Attempt{Nonce: 5, ResponseDuration: time.Second, OutputTokens: 40})
	recordOn(t, book, testEscrow,
		Attempt{Nonce: 9, ResponseDuration: 3 * time.Second},
		Attempt{Nonce: 13, ResponseDuration: 3 * time.Second, OutputTokens: -1},
	)

	assertResponse(t, "participant", recordOf(t, book, participantFor(1), testModel).ResponseTiming, 1000, 1, 40)
	assertResponseModel(t, responseModelOf(t, onlyEpoch(t, book), testModel), responseOf(1000, 1, 40), `{"1164":1}`, [3]uint64{1164, 1164, 1164})

	recordOn(t, book, testEscrow, Attempt{Nonce: 9, ResponseDuration: 3 * time.Second, OutputTokens: 20})

	assertResponse(t, "participant", recordOf(t, book, participantFor(1), testModel).ResponseTiming, 4000, 2, 60)
}

// Test flow:
//  1. Record attempts of 1.4 ms, 1.5 ms and 2.5 ms on a fresh book, one on each of three slots.
//  2. Assert the slots carry 1, 2 and 3 ms, the nearest millisecond rather than the truncated one.
func TestAResponseDurationIsKeptInTheNearestMillisecond(t *testing.T) {
	book := newTestBook(t, 4)
	recordOn(t, book, testEscrow,
		Attempt{Nonce: 5, ResponseDuration: 1400 * time.Microsecond, OutputTokens: 10},
		Attempt{Nonce: 6, ResponseDuration: 1500 * time.Microsecond, OutputTokens: 10},
		Attempt{Nonce: 7, ResponseDuration: 2500 * time.Microsecond, OutputTokens: 10},
	)

	for slot, want := range map[int]uint64{1: 1, 2: 2, 3: 3} {
		assertResponse(t, "slot", recordOf(t, book, participantFor(slot), testModel).ResponseTiming, want, 1, 10)
	}
}

// Test flow:
//  1. Read the largest response bound of this build and the default hard timeout of an attempt.
//  2. Assert the bound is not below the timeout.
//  3. Record an attempt of 30 minutes, past the largest bound.
//  4. Assert it falls in the overflow bucket and every percentile reads as the largest bound.
func TestTheLargestResponseBoundCoversTheDefaultHardTimeoutAndLongerReadsAsOverflow(t *testing.T) {
	largest := responseScale.upperBound(responseBoundedCount - 1)
	if timeout := (engine.EscalationPolicy{}).HardTimeoutOrDefault(); largest < timeout {
		t.Fatalf("largest response bound = %s, want at least the default hard timeout %s", largest, timeout)
	}
	book := newTestBook(t, 4)
	recordOn(t, book, testEscrow, Attempt{Nonce: 5, ResponseDuration: 30 * time.Minute, OutputTokens: 10})

	entry := responseModelOf(t, onlyEpoch(t, book), testModel)

	if got := mustJSON(t, entry.ResponseBuckets); got != `{"`+OverflowBound+`":1}` {
		t.Fatalf("buckets = %s, want the overflow bucket alone", got)
	}
	if got := [3]uint64{entry.ResponseP50Milliseconds, entry.ResponseP95Milliseconds, entry.ResponseP99Milliseconds}; got != [3]uint64{1469368, 1469368, 1469368} {
		t.Fatalf("p50/p95/p99 = %v ms, want the largest bound three times", got)
	}
}

// Test flow:
//  1. Open escrow-2 on model-a and escrow-3 on model-b in the epoch of escrow-1, and record 1 s, 3 s and 10 s on them in turn, each with 10 tokens.
//  2. Open fourteen more escrows on model-c to model-p in that epoch and record 1 s with 10 tokens on each.
//  3. Assert model-a's entry merges both of its escrows, model-b's holds only escrow-3, and the sixteen entries come out in model order.
//  4. Assert the epoch sums every timed attempt and token.
func TestTheResponseBucketsRollUpIntoTheModelOfTheirEscrow(t *testing.T) {
	book := newTestBook(t, 4)
	openModelEscrow(t, book, otherEscrow, testModel, testEpoch, 4, 4)
	openModelEscrow(t, book, thirdEscrow, otherModel, testEpoch, 4, 0)
	recordOn(t, book, testEscrow, Attempt{Nonce: 5, ResponseDuration: time.Second, OutputTokens: 10})
	recordOn(t, book, otherEscrow, Attempt{Nonce: 5, ResponseDuration: 3 * time.Second, OutputTokens: 10})
	recordOn(t, book, thirdEscrow, Attempt{Nonce: 5, ResponseDuration: 10 * time.Second, OutputTokens: 10})
	const extraSuffixes = "cdefghijklmnop"
	wantModels := append(make([]string, 0, len(extraSuffixes)+2), testModel, otherModel)
	for _, suffix := range extraSuffixes {
		escrow, model := "escrow-"+string(suffix), "model-"+string(suffix)
		openModelEscrow(t, book, escrow, model, testEpoch, 4, 0)
		recordOn(t, book, escrow, Attempt{Nonce: 5, ResponseDuration: time.Second, OutputTokens: 10})
		wantModels = append(wantModels, model)
	}

	epoch := onlyEpoch(t, book)

	models := make([]string, 0, len(epoch.ResponseByModel))
	for _, entry := range epoch.ResponseByModel {
		models = append(models, entry.Model)
	}
	if !slices.Equal(models, wantModels) {
		t.Fatalf("response_by_model models = %v, want %v", models, wantModels)
	}
	assertResponseModel(t, epoch.ResponseByModel[0], responseOf(4000, 2, 20), `{"1164":1,"3553":1}`, [3]uint64{1164, 3553, 3553})
	assertResponseModel(t, epoch.ResponseByModel[1], responseOf(10000, 1, 10), `{"10842":1}`, [3]uint64{10842, 10842, 10842})
	assertResponse(t, "epoch", epoch.ResponseTiming, 28000, 17, 170)
}

// Test flow:
//  1. Record the same attempt with a 2 s duration and 100 tokens twice.
//  2. Assert its participant and its model carry 2000 ms over 1 attempt and 100 tokens in one bucket.
func TestAnAttemptReportedTwiceHasItsResponseTimedOnce(t *testing.T) {
	book := newTestBook(t, 4)

	for range 2 {
		recordOn(t, book, testEscrow, Attempt{Nonce: 5, ResponseDuration: 2 * time.Second, OutputTokens: 100})
	}

	assertResponse(t, "participant", recordOf(t, book, participantFor(1), testModel).ResponseTiming, 2000, 1, 100)
	assertResponseModel(t, responseModelOf(t, onlyEpoch(t, book), testModel), responseOf(2000, 1, 100), `{"2274":1}`, [3]uint64{2274, 2274, 2274})
}

// Test flow:
//  1. Time two attempts on slot 1 of a model-a escrow and two 2 s attempts and one 30 minute attempt on a model-b escrow.
//  2. Save and reload the book.
//  3. Assert the participant keeps its sums and each model keeps its own tokens, buckets and percentiles, the overflow bucket included.
func TestTheResponseSurvivesARestart(t *testing.T) {
	book := respondedBook(t)
	openModelEscrow(t, book, otherEscrow, otherModel, testEpoch, 4, 0)
	recordOn(t, book, otherEscrow,
		Attempt{Nonce: 5, ResponseDuration: 2 * time.Second, OutputTokens: 7},
		Attempt{Nonce: 9, ResponseDuration: 2 * time.Second, OutputTokens: 8},
		Attempt{Nonce: 13, ResponseDuration: 30 * time.Minute, OutputTokens: 9},
	)

	restored := saveAndReload(t, book, openTestStore(t))

	assertResponse(t, "participant", recordOf(t, restored, participantFor(1), testModel).ResponseTiming, 32000, 2, 700)
	epoch := onlyEpoch(t, restored)
	assertResponseModel(t, responseModelOf(t, epoch, testModel), responseOf(32000, 2, 700), `{"2274":1,"33087":1}`, [3]uint64{2274, 33087, 33087})
	assertResponseModel(t, responseModelOf(t, epoch, otherModel), responseOf(4000+uint64((30*time.Minute).Milliseconds()), 3, 24),
		`{"`+OverflowBound+`":1,"2274":2}`, [3]uint64{2274, 1469368, 1469368})
}

// Test flow:
//  1. For a prune and for a reset: open a timed escrow-1 and an untimed escrow-2, save, and assert escrow-1 has response rows.
//  2. Retire and prune escrow-1, or reset its epoch, and save again.
//  3. Assert no response row of escrow-1 is left in the store and no epoch is served for it.
func TestAnEscrowLeavingTheBookTakesItsResponseRowsWithIt(t *testing.T) {
	for name, remove := range map[string]func(*Book){
		"prune": func(book *Book) { book.RetireEscrow(testEscrow); book.PruneBefore(testEpoch + 5) },
		"reset": func(book *Book) { book.ResetEpoch(testEpoch) },
	} {
		book := respondedBook(t)
		openTestEscrow(t, book, otherEscrow, testEpoch+5, 4)
		store := openTestStore(t)
		if err := store.Save(t.Context(), book); err != nil {
			t.Fatalf("%s: Save(): %v", name, err)
		}
		if rows := tableRows(t, store.db, responseTables, testEscrow); rows != 3 {
			t.Fatalf("%s: response rows before = %d, want 1 timing row and 2 bucket rows", name, rows)
		}

		remove(book)
		restored := saveAndReload(t, book, store)

		if rows := tableRows(t, store.db, responseTables, testEscrow); rows != 0 {
			t.Fatalf("%s: response rows after = %d, want none", name, rows)
		}
		if epochs := restored.Epochs(QueryFilter{EpochIndex: testEpoch}); len(epochs) != 0 {
			t.Fatalf("%s: epoch %d after = %+v, want none", name, testEpoch, epochs)
		}
	}
}

func assertUnresponded(t *testing.T, book *Book) {
	t.Helper()
	assertResponse(t, "participant", recordOf(t, book, participantFor(1), testModel).ResponseTiming, 0, 0, 0)
	assertResponseModel(t, responseModelOf(t, onlyEpoch(t, book), testModel), responseOf(0, 0, 0), `null`, [3]uint64{})
}

func assertFirstContentKept(t *testing.T, book *Book) {
	t.Helper()
	assertTiming(t, "participant", recordOf(t, book, participantFor(1), testModel).FirstContentTiming, 300, 1)
}

// Test flow:
//  1. Save a book holding a ghost, timed responses and one first-content attempt, then drop both response tables and their meta key as a store written before them.
//  2. Reopen and load the store.
//  3. Assert the escrow and its counters are kept, the restored ledger carries no response and the first-content timing is kept.
func TestAStoreWrittenBeforeTheResponseTablesIsKeptRatherThanDropped(t *testing.T) {
	path := saveStore(t, respondedBook(t))
	rewriteStore(t, path,
		`DROP TABLE accounting_response`,
		`DROP TABLE accounting_response_distribution`,
		`DELETE FROM accounting_meta WHERE key = 'response_distribution_written_at'`,
	)

	_, restored := reopenStore(t, path)

	assertUnresponded(t, restored)
	assertFirstContentKept(t, restored)
}

// Test flow:
//  1. Save a book with responses, then move updated_at on as a save by a build without the response tables would.
//  2. Reopen and load the store.
//  3. Assert the escrow is kept, its response starts at zero and no response row is left.
func TestResponseRowsAnotherBuildSavedAroundAreDiscarded(t *testing.T) {
	path := saveStore(t, respondedBook(t))
	rewriteStore(t, path, `UPDATE accounting_meta SET value = '2001-01-01T00:00:00Z' WHERE key = 'updated_at'`)

	store, restored := reopenStore(t, path)

	assertUnresponded(t, restored)
	if rows := tableRows(t, store.db, responseTables, testEscrow); rows != 0 {
		t.Fatalf("response rows = %d, want none", rows)
	}
}

// Test flow:
//  1. Save a book with responses and first content, then move the response meta key off updated_at as a build that saved the first-content tables but not the response ones would.
//  2. Reopen and load the store.
//  3. Assert the response starts at zero and the first-content timing is kept.
func TestDiscardingUntrustedResponseRowsLeavesFirstContentRowsAlone(t *testing.T) {
	path := saveStore(t, respondedBook(t))
	rewriteStore(t, path, `UPDATE accounting_meta SET value = '2001-01-01T00:00:00Z' WHERE key = 'response_distribution_written_at'`)

	_, restored := reopenStore(t, path)

	assertUnresponded(t, restored)
	assertFirstContentKept(t, restored)
}

// Test flow:
//  1. Save a book with responses, then add distribution rows for its escrow at indexes 45, 255 and 256, past the overflow bucket at 44.
//  2. Reopen and load the store.
//  3. Assert the model keeps the buckets it was saved with and none of the added rows.
func TestAResponseBucketIndexPastTheOverflowBucketIsSkippedOnLoad(t *testing.T) {
	path := saveStore(t, respondedBook(t))
	rewriteStore(t, path, `INSERT INTO accounting_response_distribution VALUES ('escrow-1', 45, 7), ('escrow-1', 255, 7), ('escrow-1', 256, 7)`)

	_, restored := reopenStore(t, path)

	assertResponseModel(t, responseModelOf(t, onlyEpoch(t, restored), testModel), responseOf(32000, 2, 700),
		`{"2274":1,"33087":1}`, [3]uint64{2274, 33087, 33087})
}

// Test flow:
//  1. Record the two timed attempts of a responded book and request the current-epoch participants route.
//  2. Assert slot 1's participant object and each of its slot objects carry the three sums and no distribution.
//  3. Request the epochs route and assert the epoch object carries the three sums and one response_by_model entry with exactly the model, the three sums, the buckets and the three percentiles.
func TestTheSurfaceServesTheResponseDistributionPerModelAndOnlyTheSumsPerParticipant(t *testing.T) {
	book := respondedBook(t)
	timing := map[string]any{"response_ms_total": 32000, "response_attempts": 2, "response_output_tokens": 700}

	var participants struct {
		Participants []map[string]any `json:"participants"`
	}
	decodeBody(t, serve(t, book, "/api/v1/epochs/current/participants").Body.Bytes(), &participants)
	var timed map[string]any
	for _, participant := range participants.Participants {
		if participant["participant"] == participantFor(1) {
			timed = participant
		}
	}
	assertServed(t, "participant", timed, timing)
	assertNoDistribution(t, "participant", timed, responseDistributionFields)
	slots, _ := timed["slots"].([]any)
	if len(slots) != 1 {
		t.Fatalf("participant slots = %v, want one", timed["slots"])
	}
	slot, _ := slots[0].(map[string]any)
	assertServed(t, "slot", slot, timing)
	assertNoDistribution(t, "slot", slot, responseDistributionFields)

	var epochs struct {
		Epochs []map[string]any `json:"epochs"`
	}
	decodeBody(t, serve(t, book, "/api/v1/epochs").Body.Bytes(), &epochs)
	if len(epochs.Epochs) != 1 {
		t.Fatalf("epochs route = %d summaries, want 1", len(epochs.Epochs))
	}
	assertServed(t, "epoch", epochs.Epochs[0], timing)
	byModel := mustJSON(t, epochs.Epochs[0]["response_by_model"])
	want := `[{"model":"model-a","response_attempts":2,"response_buckets":{"2274":1,"33087":1},"response_ms_total":32000,` +
		`"response_output_tokens":700,"response_p50_ms":2274,"response_p95_ms":33087,"response_p99_ms":33087}]`
	if byModel != want {
		t.Fatalf("response_by_model = %s, want %s", byModel, want)
	}
}

var responseDistributionFields = []string{"response_buckets", "response_p50_ms", "response_p95_ms", "response_p99_ms", "response_by_model"}

// Test flow:
//  1. Record two timed attempts and a 30 minute one and request the epochs route.
//  2. Decode the response into the ledger's own summary type.
//  3. Assert the decoded model buckets are the served ones, overflow included.
//  4. Assert a bucket key that is not one of the bounds is refused and leaves the bucket it was decoded into as it was.
func TestAServedEpochDecodesItsResponseIntoTheLedgersOwnType(t *testing.T) {
	book := respondedBook(t)
	recordOn(t, book, testEscrow, Attempt{Nonce: 13, ResponseDuration: 30 * time.Minute, OutputTokens: 10})

	var body struct {
		Epochs []EpochSummary `json:"epochs"`
	}
	decodeBody(t, serve(t, book, "/api/v1/epochs").Body.Bytes(), &body)

	if len(body.Epochs) != 1 {
		t.Fatalf("epochs route = %d summaries, want 1", len(body.Epochs))
	}
	if got := mustJSON(t, responseModelOf(t, body.Epochs[0], testModel).ResponseBuckets); got != `{"`+OverflowBound+`":1,"2274":1,"33087":1}` {
		t.Fatalf("decoded buckets = %s, want the served ones", got)
	}
	var decoded ResponseBuckets
	if err := json.Unmarshal([]byte(`{"2275":1}`), &decoded); err == nil {
		t.Fatalf("decoding a key between two bounds = %v, want an error", decoded)
	}
	kept := ResponseBucket(7)
	if err := kept.UnmarshalText([]byte("2275")); err == nil || kept != 7 {
		t.Fatalf("UnmarshalText(2275) = %v leaving %d, want an error and bucket 7 untouched", err, kept)
	}
}
