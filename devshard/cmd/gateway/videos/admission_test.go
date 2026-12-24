package videos

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/scheduler"
	"devshard/user"
)

const (
	onlyHost         = "host-a"
	windowOfOneVideo = 100_000
)

type oneHostFleet struct{ balance uint64 }

func (f oneHostFleet) Candidates(string) []scheduler.Escrow {
	return []scheduler.Escrow{{ID: videoEscrow, Model: videoModel, Session: f}}
}

func (oneHostFleet) RetiredAtNonceCap(string) (scheduler.Escrow, bool) {
	return scheduler.Escrow{}, false
}
func (oneHostFleet) EscrowWeight(string, string) float64 { return 1 }
func (oneHostFleet) Ejected(string, string) bool         { return false }
func (oneHostFleet) Snapshot() chain.PhaseSnapshot       { return chain.PhaseSnapshot{} }

func (oneHostFleet) Advance(decide func(scheduler.HostBinding) scheduler.NonceIntent) (scheduler.Prepared, error) {
	if !decide(scheduler.HostBinding{Nonce: 1, Participant: onlyHost}).Commit {
		return nil, nil
	}
	return &user.PreparedInference{}, nil
}
func (oneHostFleet) ParticipantKeys() []string   { return []string{onlyHost} }
func (oneHostFleet) SlotParticipants() []string  { return []string{onlyHost} }
func (oneHostFleet) GroupSize() int              { return 1 }
func (oneHostFleet) LatestNonce() uint64         { return 0 }
func (f oneHostFleet) Balance() uint64           { return f.balance }
func (oneHostFleet) TokenPrice() uint64          { return 1 }
func (oneHostFleet) FeePerNonce() uint64         { return 0 }
func (oneHostFleet) ChatBudgetSpent(string) bool { return false }

func scheduledBy(t *testing.T, fleet oneHostFleet, limiter *limits.ParticipantLimiter, around *world) *Service {
	t.Helper()
	settings := config.Defaults()
	router, err := scheduler.NewScheduler(scheduler.Deps{
		Escrows: fleet, Capacity: fleet, Limiter: limiter, Perf: fleet, Snapshots: fleet, Config: config.NewHolder(&settings),
	})
	if err != nil {
		t.Fatalf("NewScheduler() = %v", err)
	}
	t.Cleanup(router.Stop)
	service := around.service(t)
	service.deps.Picker = router
	return service
}

func limiterWithRoomForOneVideo() *limits.ParticipantLimiter {
	return limits.NewParticipantLimiter(limits.ParticipantConfig{
		Pricing: limits.WindowPricing{FallbackContextTokens: windowOfOneVideo, FallbackOutputTokens: windowOfOneVideo},
	}, time.Now)
}

func orderForTwoAHost(id string) Order {
	placed := order(id)
	placed.MaxPerHost = 2
	return placed
}

// Test flow:
//  1. Give the real scheduler one host whose output window holds one video's price but not two, allow two videos a host, and keep every first send open.
//  2. Order three videos.
//  3. Assert the first two are admitted with no tokens in flight in the host's window, and the third is refused by the per-host limit.
func TestAVideoBooksNoTokensInItsHostsWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		around := newWorld(onlyHost)
		answered := make(chan struct{})
		around.send = func(_ int, _ io.Writer, onReceipt func()) error {
			onReceipt()
			<-answered
			return context.Canceled
		}
		limiter := limiterWithRoomForOneVideo()
		service := scheduledBy(t, oneHostFleet{balance: 1_000_000}, limiter, around)
		defer close(answered)

		for _, id := range []string{"video-1", "video-2"} {
			if _, err := service.Create(t.Context(), orderForTwoAHost(id)); err != nil {
				t.Fatalf("%s: Create() = %v, want it admitted beside the ones being sent", id, err)
			}
		}
		if window, _ := limiter.WindowFor(onlyHost, videoModel); window.InflightOutputTokens != 0 || window.InflightInputTokens != 0 {
			t.Errorf("tokens in flight = %d in, %d out; want none for a video", window.InflightInputTokens, window.InflightOutputTokens)
		}
		if _, err := service.Create(t.Context(), orderForTwoAHost("video-3")); !errors.Is(err, ErrHostsFull) {
			t.Errorf("the third: Create() = %v, want ErrHostsFull", err)
		}
	})
}

// Test flow:
//  1. Price an order the way the chain does: the bytes of its body and the video's tokens.
//  2. Order it from an escrow that holds exactly that much, and from one that is a token short.
//  3. Assert only the first is admitted: a video outside the host's window is still paid for by its escrow.
func TestAnEscrowMustHoldAVideosWholePrice(t *testing.T) {
	placed := orderForTwoAHost("video-1")
	body, err := placed.Request.hostBody()
	if err != nil {
		t.Fatalf("hostBody() = %v", err)
	}
	price := uint64(len(body)) + placed.Request.Tokens()
	for _, testCase := range []struct {
		name    string
		balance uint64
		want    error
	}{
		{"the whole price", price, nil},
		{"a token short", price - 1, scheduler.ErrNoEscrowCapacity},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := scheduledBy(t, oneHostFleet{balance: testCase.balance}, limiterWithRoomForOneVideo(), newWorld(onlyHost))
				if _, err := service.Create(t.Context(), placed); !errors.Is(err, testCase.want) {
					t.Errorf("Create() = %v, want %v", err, testCase.want)
				}
			})
		})
	}
}
