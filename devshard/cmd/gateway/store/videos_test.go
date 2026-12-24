package store

import (
	"slices"
	"testing"
	"time"
)

func videoRecord(id string, createdAt time.Time) VideoRecord {
	return VideoRecord{
		ID: id, Caller: "key-1", RequestHash: "hash of " + id, Model: "wan", EscrowID: "7", Nonce: 42, PrivateKeyEnv: "OWNER_KEY",
		Participant: "host-a", HostURL: "https://host-a/devshard/v1",
		Width: 1280, Height: 720, Seconds: 5, FPS: 24, Tokens: 108_000,
		Status: VideoQueued, CreatedAt: createdAt, Deadline: createdAt.Add(time.Hour),
	}
}

func openedStore(t *testing.T, storageDir string) *Store {
	t.Helper()
	opened, err := Open(storageDir)
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return opened
}

// Test flow:
//  1. Save two videos, finish the first as failed, and open the store again.
//  2. Assert the first reads back whole with only its state changed, and the list of unfinished ones holds only the second.
func TestAVideosRecordOutlivesARestart(t *testing.T) {
	storageDir := t.TempDir()
	startedAt := time.Unix(1_700_000_000, 0).UTC()
	before := openedStore(t, storageDir)
	first, second := videoRecord("video-1", startedAt), videoRecord("video-2", startedAt.Add(time.Second))
	for _, video := range []VideoRecord{first, second} {
		if err := before.SaveVideo(t.Context(), video); err != nil {
			t.Fatalf("SaveVideo() = %v", err)
		}
	}
	first.Status, first.Progress, first.Failure = VideoFailed, 40, VideoFailureHostBusy
	if err := before.SaveVideo(t.Context(), first); err != nil {
		t.Fatalf("SaveVideo() = %v", err)
	}
	if err := before.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}

	after := openedStore(t, storageDir)
	if got, found, err := after.Video(t.Context(), "video-1"); err != nil || !found || got != first {
		t.Errorf("Video() = %+v, %t, %v; want %+v", got, found, err, first)
	}
	if open, err := after.UnfinishedVideos(t.Context()); err != nil || !slices.Equal(open, []VideoRecord{second}) {
		t.Errorf("UnfinishedVideos() = %+v, %v; want the second alone", open, err)
	}
}

// Test flow:
//  1. Save a video a day old and a fresh one, forget everything whose deadline passed an hour ago, then delete the fresh one by name.
//  2. Assert each call removes exactly its own.
func TestVideosAreForgottenByAgeAndByName(t *testing.T) {
	opened := openedStore(t, t.TempDir())
	now := time.Unix(1_700_000_000, 0).UTC()
	for _, video := range []VideoRecord{videoRecord("old", now.Add(-24*time.Hour)), videoRecord("fresh", now)} {
		if err := opened.SaveVideo(t.Context(), video); err != nil {
			t.Fatalf("SaveVideo() = %v", err)
		}
	}
	remaining := func() (ids []string) {
		videos, err := opened.UnfinishedVideos(t.Context())
		if err != nil {
			t.Fatalf("UnfinishedVideos() = %v", err)
		}
		for _, video := range videos {
			ids = append(ids, video.ID)
		}
		return ids
	}
	if err := opened.DeleteVideosBefore(t.Context(), now.Add(-time.Hour)); err != nil || !slices.Equal(remaining(), []string{"fresh"}) {
		t.Errorf("DeleteVideosBefore() = %v, left %v", err, remaining())
	}
	if err := opened.DeleteVideo(t.Context(), "fresh"); err != nil || len(remaining()) != 0 {
		t.Errorf("DeleteVideo() = %v, left %v", err, remaining())
	}
}
