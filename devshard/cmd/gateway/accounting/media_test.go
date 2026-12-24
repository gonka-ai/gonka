package accounting

import "testing"

func mediaModelOf(t *testing.T, epoch EpochSummary, model string) MediaTotals {
	t.Helper()
	for _, entry := range epoch.MediaByModel {
		if entry.Model == model {
			return entry.MediaTotals
		}
	}
	t.Fatalf("epoch %d carries no media for %s: %+v", epoch.EpochIndex, model, epoch.MediaByModel)
	return MediaTotals{}
}

func assertMedia(t *testing.T, level string, got, want MediaTotals) {
	t.Helper()
	if got != want {
		t.Fatalf("%s media = %+v, want %+v", level, got, want)
	}
}

var (
	twoPictures     = MediaTotals{ImageRequests: 1, Images: 2, ImagePixels: 1_000_000, ImageTokens: 1_276}
	pictureAndVideo = MediaTotals{ImageRequests: 1, Images: 1, ImagePixels: 784, ImageTokens: 1, VideoRequests: 1, Videos: 1}
	twoClips        = MediaTotals{AudioRequests: 1, AudioClips: 2}
	madeVideo       = MediaTotals{GeneratedVideos: 1, GeneratedVideoSeconds: 4}
	lostVideo       = MediaTotals{FailedVideos: 1}
)

func mediaBook(t *testing.T) *Book {
	t.Helper()
	book := newTestBook(t, 4)
	openModelEscrow(t, book, otherEscrow, otherModel, testEpoch, 4, 0)
	recordOn(t, book, testEscrow,
		Attempt{Nonce: 5, Media: twoPictures},
		Attempt{Nonce: 9, Media: pictureAndVideo},
		Attempt{Nonce: 13, Media: twoClips},
		Attempt{Nonce: 6, OutputTokens: 50},
	)
	recordOn(t, book, otherEscrow, Attempt{Nonce: 5, Media: madeVideo}, Attempt{Nonce: 6, Media: lostVideo})
	return book
}

func assertMediaBook(t *testing.T, book *Book) {
	t.Helper()
	chat := MediaTotals{ImageRequests: 2, Images: 3, ImagePixels: 1_000_784, ImageTokens: 1_277, VideoRequests: 1, Videos: 1, AudioRequests: 1, AudioClips: 2}
	video := MediaTotals{GeneratedVideos: 1, GeneratedVideoSeconds: 4, FailedVideos: 1}
	whole := chat
	whole.add(video)
	assertMedia(t, "slot 1", recordOf(t, book, participantFor(1), testModel).Media, chat)
	assertMedia(t, "slot 2", recordOf(t, book, participantFor(2), testModel).Media, MediaTotals{})
	assertMedia(t, "slot 1 of the video model", recordOf(t, book, participantFor(1), otherModel).Media, madeVideo)
	assertMedia(t, "slot 2 of the video model", recordOf(t, book, participantFor(2), otherModel).Media, lostVideo)
	epoch := onlyEpoch(t, book)
	assertMedia(t, "epoch", epoch.Media, whole)
	assertMedia(t, testModel, mediaModelOf(t, epoch, testModel), chat)
	assertMedia(t, otherModel, mediaModelOf(t, epoch, otherModel), video)
}

// Test flow:
//  1. Record two answers with images and a video and one with audio on slot 1 of a chat model, a text answer on its slot 2, and a made and a lost video on two slots of a video model.
//  2. Assert each participant, the epoch and each model carry the sums of their own answers, and the text answer adds nothing.
//  3. Save and reload the book and assert the same.
func TestTheMediaReachesTheParticipantTheEpochAndTheModelAndSurvivesARestart(t *testing.T) {
	book := mediaBook(t)

	assertMediaBook(t, book)
	assertMediaBook(t, saveAndReload(t, book, openTestStore(t)))
}

// Test flow:
//  1. Record the same answer with two pictures twice.
//  2. Assert its participant counts them once.
//  3. Record an attempt without media and then again with it, and assert the empty report did not mark it as counted.
func TestAnAttemptReportedTwiceHasItsMediaCountedOnce(t *testing.T) {
	book := newTestBook(t, 4)
	for range 2 {
		recordOn(t, book, testEscrow, Attempt{Nonce: 5, Media: twoPictures})
	}
	assertMedia(t, "reported twice", recordOf(t, book, participantFor(1), testModel).Media, twoPictures)

	recordOn(t, book, testEscrow, Attempt{Nonce: 6})
	recordOn(t, book, testEscrow, Attempt{Nonce: 6, Media: madeVideo})
	assertMedia(t, "reported late", recordOf(t, book, participantFor(2), testModel).Media, madeVideo)
}

// Test flow:
//  1. Save a book with media and assert only the slots that counted some have a row.
//  2. Reset its epoch, save again, and assert no media row is left.
func TestAnEscrowLeavingTheBookTakesItsMediaRowsWithIt(t *testing.T) {
	book, store := mediaBook(t), openTestStore(t)
	if err := store.Save(t.Context(), book); err != nil {
		t.Fatalf("Save(): %v", err)
	}
	if rows := tableRows(t, store.db, mediaTables, testEscrow); rows != 1 {
		t.Fatalf("media rows = %d, want the one slot that answered with media", rows)
	}

	book.ResetEpoch(testEpoch)
	saveAndReload(t, book, store)

	if rows := tableRows(t, store.db, mediaTables, testEscrow); rows != 0 {
		t.Fatalf("media rows after the reset = %d, want none", rows)
	}
}

// Test flow:
//  1. Save a book with media, then drop the media table and its meta key as a store written before them, or move updated_at on as a save by a build without the table would.
//  2. Reopen and load the store.
//  3. Assert the escrow and its output tokens are kept and its media starts at zero.
func TestAStoreAnotherBuildWroteKeepsItsRowsAndStartsItsMediaAtZero(t *testing.T) {
	for name, statements := range map[string][]string{
		"before the table": {`DROP TABLE accounting_media`, `DELETE FROM accounting_meta WHERE key = 'media_written_at'`},
		"saved around it":  {`UPDATE accounting_meta SET value = '2001-01-01T00:00:00Z' WHERE key = 'updated_at'`},
	} {
		t.Run(name, func(t *testing.T) {
			book := newTestBook(t, 4)
			recordOn(t, book, testEscrow, Attempt{Nonce: 5, Media: twoPictures}, Attempt{Nonce: 6, OutputTokens: 50})
			path := saveStore(t, book)
			rewriteStore(t, path, statements...)

			_, restored := reopenStore(t, path)

			assertMedia(t, "epoch", onlyEpoch(t, restored).Media, MediaTotals{})
			if tokens := recordOf(t, restored, participantFor(2), testModel).OutputTokens; tokens != 50 {
				t.Fatalf("output tokens = %d, want the 50 the store held", tokens)
			}
		})
	}
}

// Test flow:
//  1. Save a book with pictures, then drop the audio columns as a store written before them.
//  2. Reopen and load the store.
//  3. Assert the pictures are kept and the audio starts at zero.
func TestAStoreWithoutTheAudioColumnsKeepsItsMedia(t *testing.T) {
	book := newTestBook(t, 4)
	recordOn(t, book, testEscrow, Attempt{Nonce: 5, Media: twoPictures}, Attempt{Nonce: 9, Media: twoClips})
	path := saveStore(t, book)
	alterStore(t, path, `ALTER TABLE accounting_media DROP COLUMN audio_requests`, `ALTER TABLE accounting_media DROP COLUMN audio_clips`)

	_, restored := reopenStore(t, path)

	assertMedia(t, "epoch", onlyEpoch(t, restored).Media, twoPictures)
}

// Test flow:
//  1. Save a book with media in a store this build made, and in one it upgraded from a store without the audio columns.
//  2. Write the media row again as an older build does, naming no audio column.
//  3. Reopen and load the store, and assert the media is kept and the audio reads zero.
func TestAnOlderBuildCanWriteItsMediaBetweenTwoRunsOfThisOne(t *testing.T) {
	const olderColumns = `escrow_id, slot_id, image_requests, images, image_pixels, image_tokens, video_requests, videos, generated_videos, generated_video_seconds, failed_videos`
	for name, isUpgraded := range map[string]bool{"made by this build": false, "upgraded by it": true} {
		t.Run(name, func(t *testing.T) {
			book := newTestBook(t, 4)
			recordOn(t, book, testEscrow, Attempt{Nonce: 5, Media: twoPictures})
			path := saveStore(t, book)
			if isUpgraded {
				alterStore(t, path, `ALTER TABLE accounting_media DROP COLUMN audio_requests`, `ALTER TABLE accounting_media DROP COLUMN audio_clips`)
				reopenStore(t, path)
			}
			alterStore(t, path,
				`CREATE TABLE older_rows AS SELECT `+olderColumns+` FROM accounting_media`, `DELETE FROM accounting_media`,
				`INSERT INTO accounting_media (`+olderColumns+`) SELECT `+olderColumns+` FROM older_rows`, `DROP TABLE older_rows`,
			)

			_, restored := reopenStore(t, path)

			assertMedia(t, "epoch", onlyEpoch(t, restored).Media, twoPictures)
		})
	}
}

// Test flow:
//  1. Request the participants and the epochs of a book with media.
//  2. Assert the participant, its slot and the epoch carry the block under its wire names, and the epoch one entry for each model.
func TestTheSurfaceServesTheMediaOnEveryLevel(t *testing.T) {
	book := newTestBook(t, 4)
	recordOn(t, book, testEscrow, Attempt{Nonce: 5, Media: pictureAndVideo}, Attempt{Nonce: 9, Media: madeVideo}, Attempt{Nonce: 13, Media: lostVideo})
	const counted = `"audio_clips":0,"audio_requests":0,"failed_videos":1,"generated_video_seconds":4,"generated_videos":1,"image_pixels":784,"image_requests":1,"image_tokens":1,"images":1,`
	const block = `{` + counted + `"video_requests":1,"videos":1}`

	var participants struct {
		Participants []map[string]any `json:"participants"`
	}
	decodeBody(t, serve(t, book, "/api/v1/epochs/current/participants").Body.Bytes(), &participants)
	for _, participant := range participants.Participants {
		if participant["participant"] != participantFor(1) {
			continue
		}
		slot, _ := participant["slots"].([]any)[0].(map[string]any)
		if mustJSON(t, participant["media"]) != block || mustJSON(t, slot["media"]) != block {
			t.Errorf("participant media = %s, slot media = %s, want %s", mustJSON(t, participant["media"]), mustJSON(t, slot["media"]), block)
		}
	}

	var epochs struct {
		Epochs []map[string]any `json:"epochs"`
	}
	decodeBody(t, serve(t, book, "/api/v1/epochs").Body.Bytes(), &epochs)
	if len(epochs.Epochs) != 1 || mustJSON(t, epochs.Epochs[0]["media"]) != block {
		t.Fatalf("epochs = %+v, want one with media %s", epochs.Epochs, block)
	}
	if got, want := mustJSON(t, epochs.Epochs[0]["media_by_model"]), `[{`+counted+`"model":"model-a","video_requests":1,"videos":1}]`; got != want {
		t.Fatalf("media_by_model = %s, want %s", got, want)
	}
}
