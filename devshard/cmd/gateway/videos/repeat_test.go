package videos

import (
	"context"
	"testing"
	"testing/synctest"

	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/store"
)

func sameRequest(first Order, id string) Order {
	first.ID = id
	return first
}

func wantVideo(t *testing.T, service *Service, placed Order, id string, status store.VideoStatus) {
	t.Helper()
	if video, err := service.Create(t.Context(), placed); err != nil || video.ID != id || video.Status != status {
		t.Errorf("order %s: Create() = %s, %s, %v; want %s, %s", placed.ID, video.ID, video.Status, err, id, status)
	}
}

func (w *world) wantVideos(t *testing.T, want int) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.picked) != want || len(w.records) != want {
		t.Errorf("nonces = %d, records = %d; want %d of each", len(w.picked), len(w.records), want)
	}
}

type heldPicker struct {
	Picker
	opened chan struct{}
}

func (p heldPicker) Pick(ctx context.Context, request scheduler.RequestProfile) (scheduler.Assignment, error) {
	<-p.opened
	return p.Picker.Pick(ctx, request)
}

type watchedRecords struct {
	Records
	id     string
	onOver func()
}

func (r watchedRecords) SaveVideo(ctx context.Context, video store.VideoRecord) error {
	err := r.Records.SaveVideo(ctx, video)
	if video.ID == r.id && video.Status != store.VideoQueued && video.Status != store.VideoInProgress {
		r.onOver()
	}
	return err
}

// Test flow:
//  1. Order a video on the only host, which may make one at a time, and place the same order again while it is queued and while it is in progress.
//  2. Assert each repeat gets the first video with its status of that moment, and one nonce and one record were made in all.
func TestARepeatedOrderGetsTheVideoInProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a")
		service := around.service(t)
		first := order("video-1")

		wantVideo(t, service, first, "video-1", store.VideoQueued)
		wantVideo(t, service, sameRequest(first, "video-2"), "video-1", store.VideoQueued)
		synctest.Wait()
		around.hostSays(HostState{Status: store.VideoInProgress}, nil)
		passPolls(1)
		wantVideo(t, service, sameRequest(first, "video-3"), "video-1", store.VideoInProgress)

		around.wantVideos(t, 1)
	})
}

// Test flow:
//  1. Let a video complete, and another fail, and place the same order again the moment its end can be read.
//  2. Assert the order makes a video of its own.
func TestAnOrderAfterItsVideoIsOverMakesANewOne(t *testing.T) {
	for _, testCase := range []struct {
		status store.VideoStatus
		record string
	}{
		{store.VideoCompleted, completedRecord},
		{store.VideoFailed, busyRecord},
	} {
		t.Run(string(testCase.status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				around := newWorld("host-a")
				around.send = takesTheNonceThenAnswers(testCase.record)
				service := around.service(t)
				first := order("video-1")
				service.deps.Records = watchedRecords{Records: around, id: "video-1", onOver: func() {
					wantVideo(t, service, sameRequest(first, "video-2"), "video-2", store.VideoQueued)
				}}

				wantVideo(t, service, first, "video-1", store.VideoQueued)
				synctest.Wait()
				around.hostSays(HostState{Status: testCase.status}, nil)
				passPolls(1)

				if ended := around.of("video-1").Status; ended != testCase.status {
					t.Errorf("the first video ended %s, want %s", ended, testCase.status)
				}
				around.wantVideos(t, 2)
			})
		})
	}
}

// Test flow:
//  1. While a video is being made, place an order that differs in its caller or in one field, and the same order twice without a key.
//  2. Assert each order makes a video of its own.
func TestAnotherOrderIsNotARepeat(t *testing.T) {
	seed, steps, scale := int64(7), uint64(30), 4.5
	for _, testCase := range []struct {
		name      string
		anonymous bool
		change    func(*Order)
	}{
		{"another caller", false, func(next *Order) { next.Caller = "key-2" }},
		{"another seed", false, func(next *Order) { next.Request.Seed = &seed }},
		{"another number of steps", false, func(next *Order) { next.Request.NumInferenceSteps = &steps }},
		{"another guidance scale", false, func(next *Order) { next.Request.GuidanceScale = &scale }},
		{"another negative prompt", false, func(next *Order) { next.Request.NegativePrompt = "dogs" }},
		{"no key", true, func(*Order) {}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				around := newWorld("host-a", "host-b")
				service := around.service(t)
				first := order("video-1")
				first.Anonymous = testCase.anonymous
				second := sameRequest(first, "video-2")
				testCase.change(&second)

				wantVideo(t, service, first, "video-1", store.VideoQueued)
				wantVideo(t, service, second, "video-2", store.VideoQueued)

				around.wantVideos(t, 2)
			})
		})
	}
}

// Test flow:
//  1. Hold the scheduler while two equal orders arrive, then let it go on.
//  2. Assert both get the same video, made with one nonce.
func TestTwoEqualOrdersAtOnceMakeOneVideo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a", "host-b")
		service := around.service(t)
		opened := make(chan struct{})
		service.deps.Picker = heldPicker{Picker: around, opened: opened}
		first := order("video-1")
		given := make(chan string, 2)
		for _, placed := range []Order{first, sameRequest(first, "video-2")} {
			go func() {
				video, err := service.Create(t.Context(), placed)
				if err != nil {
					t.Errorf("order %s: Create() = %v", placed.ID, err)
				}
				given <- video.ID
			}()
		}
		synctest.Wait()
		close(opened)

		if one, other := <-given, <-given; one != other {
			t.Errorf("videos = %s and %s, want the same one", one, other)
		}
		around.wantVideos(t, 1)
	})
}

// Test flow:
//  1. Stop the service while a video is being made, start another on the same records, and place the same order again.
//  2. Assert it gets the first video without another nonce.
func TestARepeatIsKnownAfterARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld("host-a", "host-b")
		before := around.service(t)
		first := order("video-1")
		wantVideo(t, before, first, "video-1", store.VideoQueued)
		synctest.Wait()
		before.Stop()

		after := around.service(t)
		if err := after.Resume(t.Context()); err != nil {
			t.Fatalf("Resume() = %v", err)
		}
		wantVideo(t, after, sameRequest(first, "video-2"), "video-1", store.VideoQueued)

		around.wantVideos(t, 1)
	})
}
