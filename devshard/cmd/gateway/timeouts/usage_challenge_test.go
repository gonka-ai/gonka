package timeouts

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUsageChallengeFlushRunsEachEntryOnceAndKeepsItsSuccessor(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 1_000)
	// Flush ignores claims, so a claimed action runs only inside Flush.
	release := schedule.Claim("escrow", 7)
	defer release()

	var runs, tried, replaced int
	action := Action{
		EscrowID: "escrow", Nonce: 7, Kind: UsageChallenge, MarkMs: 200, HoldRetries: true,
		Tried: func() { tried++ },
		Run: func(ctx context.Context) Result {
			runs++
			next := Action{
				EscrowID: "escrow", Nonce: 7, Kind: UsageChallenge, MarkMs: 300, HoldRetries: true,
				Run: func(ctx context.Context) Result {
					runs++
					return Result{Applied: Flushing(ctx)}
				},
			}
			return Result{Next: &next, Applied: Flushing(ctx)}
		},
	}
	require.True(t, schedule.RegisterIfAbsent(action))
	due, applied, failed := schedule.Flush(t.Context(), "escrow", 8)
	require.Equal(t, []int{1, 1, 0}, []int{due, applied, failed})
	require.Equal(t, 1, runs)
	require.Equal(t, 1, tried)
	require.True(t, known(schedule, "escrow", 7, UsageChallenge))

	action.Run = func(context.Context) Result {
		replaced++
		return Result{}
	}
	require.False(t, schedule.RegisterIfAbsent(action))
	due, applied, failed = schedule.Flush(t.Context(), "escrow", 8)
	require.Equal(t, []int{1, 1, 0}, []int{due, applied, failed})
	require.Equal(t, 2, runs)
	require.Zero(t, replaced)
	require.Equal(t, 1, tried)
	require.False(t, known(schedule, "escrow", 7, UsageChallenge))
}

func TestUsageChallengeCancellationAndPanicReleaseHoldsExactlyOnce(t *testing.T) {
	for _, mode := range []string{"applied", "refused", "panic", "cancel_before_run", "cancel_running", "close_running", "stop_running", "stop_waiting"} {
		t.Run(mode, func(t *testing.T) {
			schedule, _ := newTestSchedule(t, 8)
			ctx, cancel := context.WithTimeout(t.Context(), wait)
			defer cancel()
			holdTaken, entered, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
			details := make(chan string, 1)
			var released, tried atomic.Int64
			schedule.Open("escrow", Lane{Hold: func() (func(), bool) {
				close(holdTaken)
				return func() { released.Add(1) }, true
			}})
			require.True(t, schedule.RegisterIfAbsent(Action{
				EscrowID: "escrow", Nonce: 7, Kind: UsageChallenge, MarkMs: 200, HoldRetries: true,
				Tried:    func() { tried.Add(1) },
				Finished: func(detail string) { details <- detail },
				Run: func(ctx context.Context) Result {
					close(entered)
					defer close(exited)
					switch mode {
					case "applied":
						return Result{Applied: true, Detail: "cpu_closed"}
					case "refused":
						return Result{Detail: "insufficient_fee"}
					case "panic":
						panic("handler panic")
					default:
						<-ctx.Done()
						return Result{Detail: "rpc_canceled"}
					}
				},
			}))
			select {
			case <-holdTaken:
			case <-ctx.Done():
				t.Fatal("lane never acquired its hold")
			}

			expect := "gateway_stopped"
			switch mode {
			case "cancel_before_run":
				schedule.CancelWithDetail("escrow", 7, UsageChallenge, "ml_closed")
				expect = "ml_closed"
			case "stop_waiting":
				schedule.Stop(ctx)
			default:
				schedule.FloorMoved("escrow", 200)
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("the challenge did not run at its mark")
				}
				switch mode {
				case "applied":
					expect = "cpu_closed"
				case "refused":
					expect = "insufficient_fee"
				case "panic":
					expect = "panic"
				case "cancel_running":
					schedule.CancelWithDetail("escrow", 7, UsageChallenge, "nonce_cap_reached")
					expect = "nonce_cap_reached"
				case "close_running":
					schedule.Close("escrow")
					expect = "session_closed"
				case "stop_running":
					schedule.Stop(ctx)
				}
				select {
				case <-exited:
				case <-ctx.Done():
					t.Fatal("the challenge did not exit after cancellation")
				}
			}
			select {
			case detail := <-details:
				require.Equal(t, expect, detail)
			case <-ctx.Done():
				t.Fatal("no terminal callback")
			}
			schedule.Stop(ctx)
			require.EqualValues(t, 1, released.Load())
			require.EqualValues(t, 1, tried.Load())
			require.Empty(t, details)
		})
	}
}
