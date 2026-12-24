package rpcserver

import (
	"container/list"
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/transport"
)

type modelTicket struct {
	t        *pendingTicket
	peer     string
	lane     pendingLane
	released bool
	claimed  bool
}

func checkPendingInvariants(t *testing.T, l *channelLimiter, live []*modelTicket, step int) {
	t.Helper()
	l.streamMu.Lock()
	defer l.streamMu.Unlock()
	held, draining := 0, 0
	charged := map[string]int{}
	inQueue := map[*pendingTicket]bool{}
	for _, queues := range [][pendingLanes][]*pendingTicket{queueView(l.pendingUnread), queueView(l.pendingResolving)} {
		for lane, q := range queues {
			for _, tk := range q {
				require.True(t, tk.held, "step %d: a queued ticket is held", step)
				require.Equal(t, pendingLane(lane), tk.lane, "step %d", step)
				require.False(t, inQueue[tk], "step %d: a ticket sits in one queue", step)
				inQueue[tk] = true
			}
		}
	}
	for _, m := range live {
		tk := m.t
		if tk.held {
			held++
			require.True(t, inQueue[tk], "step %d: a held ticket is queued", step)
			require.True(t, tk.charged, "step %d: a held ticket is charged", step)
		}
		if tk.charged {
			charged[tk.peer]++
		}
		if tk.draining {
			draining++
			require.True(t, tk.cut, "step %d", step)
		}
		if tk.cut {
			require.Equal(t, laneStranger, tk.lane, "step %d: only a lower rank is cut", step)
			require.False(t, tk.held, "step %d", step)
		}
		if m.released {
			require.False(t, tk.held || tk.charged || tk.draining, "step %d: a released ticket holds nothing", step)
		}
	}
	require.Equal(t, held, l.procPendingChats, "step %d: process count is the held tickets", step)
	require.LessOrEqual(t, l.procPendingChats, l.maxPendingTotal, "step %d", step)
	require.Equal(t, draining, l.drainingChats, "step %d", step)
	require.LessOrEqual(t, l.drainingChats, l.maxDrainingChats, "step %d", step)
	for peer, n := range charged {
		require.Equal(t, n, l.pendingChats[peer], "step %d: signer %s charge", step, peer)
		require.LessOrEqual(t, n, l.maxPendingPerPeer, "step %d: a signer never exceeds its cap, cut Chats included", step)
	}
	inFlight := map[string]int{}
	for _, m := range live {
		if !m.released && !m.claimed {
			inFlight[m.peer]++
		}
	}
	for peer, n := range inFlight {
		require.LessOrEqual(t, n, l.maxPendingPerPeer, "step %d: signer %s has more unfinished Chats than its cap, cut ones included", step, peer)
	}
	for peer, n := range l.pendingChats {
		require.Equal(t, charged[peer], n, "step %d: no stale charge for %s", step, peer)
	}
}

func TestChannelLimit_PendingInvariantsUnderRandomInterleavings(t *testing.T) {
	for seed := int64(1); seed <= 200; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			l := newChannelLimiter(transport.ChannelLimitConfig{}.WithDefaults(), time.Now)
			l.maxPendingPerPeer = 1 + rng.Intn(4)
			l.maxPendingTotal = 1 + rng.Intn(6)
			l.maxDrainingChats = rng.Intn(4)
			peers := []string{"gonka1a", "gonka1b", "gonka1c", "gonka1d"}
			var live []*modelTicket
			ctx := context.Background()
			for step := 0; step < 400; step++ {
				switch op := rng.Intn(5); {
				case op <= 1:
					peer := peers[rng.Intn(len(peers))]
					lane := pendingLane(rng.Intn(int(pendingLanes)))
					l.streamMu.Lock()
					full := l.procPendingChats >= l.maxPendingTotal
					underPeer := l.pendingChats[peer] < l.maxPendingPerPeer
					var victim *pendingTicket
					if full {
						victim = l.pendingVictimLocked(lane, peer)
					}
					l.streamMu.Unlock()
					tk, err := l.acquirePendingChat(ctx, peer, lane, nil)
					if !underPeer || (full && victim == nil) {
						require.Error(t, err, "step %d", step)
						break
					}
					require.NoError(t, err, "step %d: an owner with a victim available is admitted", step)
					if victim != nil {
						require.True(t, victim.cut, "step %d: the chosen victim is cut", step)
						require.NotEqual(t, peer, victim.peer, "step %d: never the requester's own Chat", step)
						require.Less(t, victim.lane, lane, "step %d", step)
					}
					live = append(live, &modelTicket{t: tk, peer: peer, lane: lane})
				case op == 2 && len(live) > 0:
					m := live[rng.Intn(len(live))]
					if !m.released && !m.claimed {
						require.Equal(t, !m.t.cut, l.pinPendingChat(m.t), "step %d: pin fails only once cut", step)
					}
				case op == 3 && len(live) > 0:
					m := live[rng.Intn(len(live))]
					if !m.released && !m.claimed {
						wasCut := m.t.cut
						ok := l.claimPendingChat(m.t)
						require.Equal(t, !wasCut, ok, "step %d: a cut Chat never claims a slot", step)
						m.claimed = ok
					}
				case len(live) > 0:
					m := live[rng.Intn(len(live))]
					if !m.released {
						l.releasePendingChat(m.t)
						l.releasePendingChat(m.t)
						m.released = true
					}
				}
				checkPendingInvariants(t, l, live, step)
			}
			for _, m := range live {
				l.releasePendingChat(m.t)
				m.released = true
			}
			checkPendingInvariants(t, l, live, -1)
			require.Zero(t, l.procPendingChats)
			require.Zero(t, l.drainingChats)
			require.Empty(t, l.pendingChats)
		})
	}
}

func queueView(qs [pendingLanes]*list.List) [pendingLanes][]*pendingTicket {
	var out [pendingLanes][]*pendingTicket
	for i, q := range qs {
		if q == nil {
			continue
		}
		for e := q.Front(); e != nil; e = e.Next() {
			out[i] = append(out[i], e.Value.(*pendingTicket))
		}
	}
	return out
}
