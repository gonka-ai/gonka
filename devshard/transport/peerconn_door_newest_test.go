package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	devtest "devshard/internal/testutil"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
)

const (
	versiondMissesPerMinute = 2
	maxAttachAttempts       = 5000
)

type fakeVersiond struct {
	mu       sync.Mutex
	now      time.Time
	live     int
	catchUp  time.Time
	settled  int
	refused  map[int]error
	attempts map[int]int
	misses   []time.Time
	total    int
}

func (f *fakeVersiond) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clockLocked()
}

func (f *fakeVersiond) clockLocked() time.Time {
	if f.now.IsZero() {
		return time.Now()
	}
	return f.now
}

func (f *fakeVersiond) attemptsOn(id int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts[id]
}

func (f *fakeVersiond) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func (f *fakeVersiond) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, rest, _ := strings.Cut(r.URL.Path, "/sessions/")
	escrowID, rpcPath, _ := strings.Cut(rest, "/rpc")
	id, err := strconv.Atoi(escrowID)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	f.mu.Lock()
	if strings.HasSuffix(rpcPath, "/Attach") {
		if f.attempts == nil {
			f.attempts = make(map[int]int)
		}
		f.attempts[id]++
	}
	now := f.clockLocked()
	f.misses = slices.DeleteFunc(f.misses, func(at time.Time) bool { return now.Sub(at) >= time.Minute })
	limited := len(f.misses) >= versiondMissesPerMinute
	dead := id != f.live || now.Before(f.catchUp)
	settled := id == f.settled
	refusal := f.refused[id]
	dead = dead && refusal == nil
	if !limited && dead {
		f.misses = append(f.misses, now)
		f.total++
	}
	f.mu.Unlock()
	if limited {
		w.Header().Set(HeaderDevshardError, DevshardErrorEscrowLookupLimited)
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}

	_, handler := rpcpbconnect.NewPeerAuthServiceHandler(&fakeChild{versiond: f, dead: dead, settled: settled, refusal: refusal})
	http.StripPrefix(strings.TrimSuffix(r.URL.Path, rpcPath), handler).ServeHTTP(w, r)
}

type fakeChild struct {
	rpcpbconnect.UnimplementedPeerAuthServiceHandler

	versiond *fakeVersiond
	dead     bool
	settled  bool
	refusal  error
}

func (c *fakeChild) Attach(context.Context, *connect.Request[rpcpb.AttachRequest]) (*connect.Response[rpcpb.AttachResponse], error) {
	if c.refusal != nil {
		return nil, c.refusal
	}
	if c.settled {
		err := connect.NewError(connect.CodeFailedPrecondition, errors.New("escrow settled"))
		err.Meta().Set(HeaderDevshardError, DevshardErrorEscrowSettled)
		return nil, err
	}
	if c.dead {
		err := connect.NewError(connect.CodeFailedPrecondition, errors.New("escrow is not open on this host"))
		err.Meta().Set(HeaderDevshardError, DevshardErrorEscrowNotFound)
		return nil, err
	}
	return connect.NewResponse(&rpcpb.AttachResponse{
		SessionToken: []byte("token"),
		ExpiresAt:    c.versiond.clock().Add(time.Hour).Unix(),
	}), nil
}

type handlerTransport struct{ handler http.Handler }

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/Watch") {
		silent, _ := io.Pipe()
		header := http.Header{"Content-Type": {"application/connect+proto"}}
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: silent, Request: r}, nil
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, r)
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return rec.Result(), nil
}

func bubblePeerReleaseChannel(t *testing.T) {
	swap := func(ch chan struct{}) chan struct{} {
		peerReleaseMu.Lock()
		defer peerReleaseMu.Unlock()
		prev := peerReleaseCh
		peerReleaseCh = ch
		return prev
	}
	prev := swap(make(chan struct{}))
	t.Cleanup(func() { swap(prev) })
}

func startThroughVersiond(t *testing.T, versiond *fakeVersiond, escrows ...int) (*PeerConn, map[int]*RPCClient) {
	const baseURL = "http://versiond.test"
	signer := devtest.MustGenerateKey(t)
	pc := NewPeerConn(PeerConnConfig{
		BaseURL:      baseURL,
		DoorEscrowID: "1",
		HostAddress:  "gonka1lockedout",
		Signer:       signer,
	})
	t.Cleanup(pc.Close)
	pc.http.Transport = handlerTransport{versiond}
	clients := make(map[int]*RPCClient, len(escrows))
	for _, id := range escrows {
		clients[id] = NewRPCClient(NewHTTPClient(baseURL, strconv.Itoa(id), signer), pc, EndpointSet{})
		t.Cleanup(clients[id].Close)
	}
	pc.refs.Add(int32(len(escrows)) + 1)
	pc.Start()
	return pc, clients
}

func attachThroughVersiond(t *testing.T, versiond *fakeVersiond, newest int) (*PeerConn, time.Duration, error) {
	srv := httptest.NewServer(versiond)
	t.Cleanup(srv.Close)

	signer := devtest.MustGenerateKey(t)
	pc := NewPeerConn(PeerConnConfig{
		BaseURL:      srv.URL,
		DoorEscrowID: "1",
		HostAddress:  "gonka1reconnect",
		Signer:       signer,
		Now:          versiond.clock,
	})
	t.Cleanup(pc.Close)
	for id := 1; id <= newest; id++ {
		client := NewRPCClient(NewHTTPClient(srv.URL, strconv.Itoa(id), signer), pc, EndpointSet{})
		t.Cleanup(client.Close)
	}

	start := versiond.clock()
	var backoff time.Duration
	var err error
	for attempt := 0; attempt < maxAttachAttempts; attempt++ {
		if _, _, err = pc.attach(); err == nil {
			break
		}
		backoff = pc.attachBackoff(backoff)
		versiond.advance(backoff)
	}
	return pc, versiond.clock().Sub(start), err
}

// Test flow:
// 1. A peer connection holds doors for escrows the host no longer has and one newer, live door.
// 2. The connection has no session, as after a network loss, and Attach is retried.
// 3. It must attach at once: no miss spent and no backoff waited, however many dead doors there are.
func TestPeerConn_AttachAfterReconnectSkipsDeadDoors(t *testing.T) {
	for _, dead := range []int{10, 100, 400} {
		t.Run(strconv.Itoa(dead), func(t *testing.T) {
			versiond := &fakeVersiond{now: time.Unix(1_800_000_000, 0), live: dead + 1}
			_, waited, err := attachThroughVersiond(t, versiond, dead+1)
			t.Logf("dead doors=%d misses=%d waited=%s", dead, versiond.total, waited)

			require.NoError(t, err, "Attach never succeeded")
			require.Zero(t, versiond.total, "misses spent on dead doors")
			require.Zero(t, waited, "backoff waited before Attach")
		})
	}
}

// Test flow:
// 1. The two newest doors are gone and an older one is live, so both misses of the minute are spent before it.
// 2. The live door is answered 429 until the window passes.
// 3. The 429 must not drop it: Attach succeeds on it after about a minute.
func TestPeerConn_AttachRateLimitKeepsLiveDoor(t *testing.T) {
	versiond := &fakeVersiond{now: time.Unix(1_800_000_000, 0), live: 1}
	pc, waited, err := attachThroughVersiond(t, versiond, 3)

	require.NoError(t, err, "Attach never succeeded")
	require.False(t, pc.doorKilled("1"))
	require.Equal(t, 2, versiond.total)
	require.GreaterOrEqual(t, waited, time.Minute)
	require.Less(t, waited, 2*time.Minute)
}

func attachRefusal(code connect.Code, message, header string) error {
	err := connect.NewError(code, errors.New(message))
	if header != "" {
		err.Meta().Set(HeaderDevshardError, header)
	}
	return err
}

// Test flow:
// 1. The host refuses the newest door for a reason of that escrow alone, and an older door is healthy.
// 2. One attach pass, over HTTP/1.1 or the HTTP/2 probe, must reach the older door, and the newest one is not killed.
// 3. Once the refusal is over, the next pass takes the newest door first again.
func TestPeerConn_RefusedNewestDoorLeavesOlderReachable(t *testing.T) {
	refusals := map[string]error{
		"version conflict":  attachRefusal(connect.CodeFailedPrecondition, "session version conflict", ""),
		"not a participant": attachRefusal(connect.CodePermissionDenied, "peer is not a known participant", ""),
		"session not found": attachRefusal(connect.CodeNotFound, "session not found", ""),
		"chain unavailable": attachRefusal(connect.CodeUnavailable, "chain unavailable", DevshardErrorChainUnavailable),
		"lookup limited":    attachRefusal(connect.CodeResourceExhausted, "too many escrow lookups", DevshardErrorEscrowLookupLimited),
	}
	for name, refusal := range refusals {
		for _, h2URL := range []string{"", "http://h2-refused.test"} {
			t.Run(name+"/h2="+strconv.FormatBool(h2URL != ""), func(t *testing.T) {
				versiond := &fakeVersiond{now: time.Unix(1_800_000_000, 0), live: 1, refused: map[int]error{2: refusal}}
				pc := newDoorPairConn(t, versiond, h2URL)

				_, _, err := pc.attach()
				require.NoError(t, err, "the older door was not reached")
				require.Equal(t, 1, versiond.attemptsOn(2))
				require.Equal(t, 1, versiond.attemptsOn(1))
				require.False(t, pc.doorKilled("2"))

				versiond.refused, versiond.live = nil, 2
				_, _, err = pc.attach()
				require.NoError(t, err)
				require.Equal(t, 2, versiond.attemptsOn(2))
				require.Equal(t, 1, versiond.attemptsOn(1))
			})
		}
	}
}

// Test flow:
// 1. The host has loaded only the oldest of six held doors and its lookup budget for this peer is spent, so it refuses every other door as lookup limited.
// 2. One attach pass sends one Attach per door, because nothing tells the client which doors the host has loaded.
// 3. The pass reaches the loaded door behind all five refusals and succeeds.
func TestPeerConn_SpentLookupBudgetStillReachesTheLoadedDoor(t *testing.T) {
	limited := attachRefusal(connect.CodeResourceExhausted, "too many escrow lookups", DevshardErrorEscrowLookupLimited)
	versiond := &fakeVersiond{now: time.Unix(1_800_000_000, 0), live: 1, refused: map[int]error{2: limited, 3: limited, 4: limited, 5: limited, 6: limited}}
	pc := newDoorPairConn(t, versiond, "")
	for _, id := range []string{"3", "4", "5", "6"} {
		pc.addDoor(id)
	}

	_, _, err := pc.attach()

	require.NoError(t, err, "the loaded door was not reached")
	for id := 1; id <= 6; id++ {
		require.Equal(t, 1, versiond.attemptsOn(id), "door %d", id)
	}
}

// Test flow:
// 1. The newest door gets an answer that holds for every door: the host is starting or stopping, or versiond limits the address.
// 2. The pass ends there, and the older door is not tried.
func TestPeerConn_HostWideRefusalEndsTheAttachPass(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for name, versiond := range map[string]*fakeVersiond{
		"initializing":   {refused: map[int]error{2: attachRefusal(connect.CodeUnavailable, "host initializing", DevshardErrorInitializing)}},
		"shutting down":  {refused: map[int]error{2: attachRefusal(connect.CodeFailedPrecondition, "host shutting down", "")}},
		"attach floor":   {refused: map[int]error{2: attachRefusal(connect.CodeResourceExhausted, "too many attaches", "")}},
		"versiond limit": {misses: []time.Time{now, now}},
	} {
		t.Run(name, func(t *testing.T) {
			versiond.now, versiond.live = now, 1
			pc := newDoorPairConn(t, versiond, "")

			_, _, err := pc.attach()
			require.Error(t, err)
			require.Equal(t, 1, versiond.attemptsOn(2))
			require.Zero(t, versiond.attemptsOn(1))
		})
	}
}

// Test flow:
// 1. The host answers the newest door "escrow lookups limited", and the older one with an error of that door alone that is no rate limit.
// 2. One attach pass tries both doors and fails, killing the older door or only skipping it.
// 3. The connection still reports Attach as rate limited, so the loop waits the limit out.
func TestPeerConn_LookupLimitedNewestDoorKeepsThePassRateLimited(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		olderRefusal error
		isKilled     bool
	}{
		{"older door killed", attachRefusal(connect.CodeFailedPrecondition, "escrow is not open on this host", DevshardErrorEscrowNotFound), true},
		{"older door skipped", attachRefusal(connect.CodePermissionDenied, "peer is not a known participant", ""), false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				versiond := &fakeVersiond{refused: map[int]error{
					2: attachRefusal(connect.CodeResourceExhausted, "too many escrow lookups", DevshardErrorEscrowLookupLimited),
					1: testCase.olderRefusal,
				}}
				pc, clients := startThroughVersiond(t, versiond, 2, 1)
				synctest.Wait()

				require.Equal(t, 1, versiond.attemptsOn(2))
				require.Equal(t, 1, versiond.attemptsOn(1))
				require.Equal(t, testCase.isKilled, pc.doorKilled("1"))
				_, isLimited := clients[2].AttachRateLimited()
				require.True(t, isLimited, "the older door's refusal hid the rate limit")
			})
		})
	}
}

func newDoorPairConn(t *testing.T, versiond *fakeVersiond, h2URL string) *PeerConn {
	pc := NewPeerConn(PeerConnConfig{
		BaseURL: "http://h2-refused.test", DialSet: PeerRPCDialSet{H2URL: h2URL}, DoorEscrowID: "1",
		HostAddress: "gonka1doorpair", Signer: devtest.MustGenerateKey(t), Now: versiond.clock,
	})
	t.Cleanup(pc.Close)
	pc.http.Transport = handlerTransport{versiond}
	pc.addDoor("1")
	pc.addDoor("2")
	return pc
}

// Test flow:
// 1. A connection holds the door of a gone escrow and a newer one for a live escrow the host's chain node has not seen yet.
// 2. The host refuses both as not found, so no usable door is left and no new one arrives.
// 3. Once the node has caught up the connection must attach on the newer door, without trying the older one again.
func TestPeerConn_LaggingHostNewestDoorIsReopened(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bubblePeerReleaseChannel(t)
		versiond := &fakeVersiond{live: 2, catchUp: time.Now().Add(90 * time.Second)}
		pc, _ := startThroughVersiond(t, versiond, 2, 1)

		time.Sleep(210 * time.Second)
		synctest.Wait()

		require.True(t, pc.Ready(), "no session after the host caught up")
		require.Equal(t, 3, versiond.attemptsOn(2))
		require.Equal(t, 1, versiond.attemptsOn(1))
	})
}

// Test flow:
// 1. The host answers "settled" for the newer held door and "not found" for the older one, so no usable door is left.
// 2. Most of an hour passes with no new door.
// 3. Only the not-found door is tried again, after 1, 2, 4, 8, 16 and 16 minutes; the settled one never is.
func TestPeerConn_LockedOutReopensUnsettledDoorWithGrowingInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		versiond := &fakeVersiond{settled: 2}
		startThroughVersiond(t, versiond, 2, 1)

		start := time.Now()
		for i, minute := range []int{0, 2, 5, 11, 23, 40, 56} {
			time.Sleep(time.Until(start.Add(time.Duration(minute)*time.Minute + 30*time.Second)))
			synctest.Wait()
			require.Equal(t, i+1, versiond.attemptsOn(1), "attempts after %d minutes", minute)
		}
		require.Equal(t, 1, versiond.attemptsOn(2))
	})
}

// Test flow:
// 1. The host refuses both held doors as not found, then the client holding the newer one closes.
// 2. No new door arrives.
// 3. The older door, still held, is the one tried again, after one minute and then two; the closed one is not.
func TestPeerConn_LockedOutReopensOnlyHeldDoor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		versiond := &fakeVersiond{}
		_, clients := startThroughVersiond(t, versiond, 2, 1)
		synctest.Wait()
		clients[2].Close()

		time.Sleep(210 * time.Second)
		synctest.Wait()

		require.Equal(t, 3, versiond.attemptsOn(1))
		require.Equal(t, 1, versiond.attemptsOn(2))
	})
}

// Test flow:
// 1. Both held doors are refused, a minute passes and the newer one is reopened.
// 2. Its client leaves before any Attach, so again no door is usable and no new refusal has arrived.
// 3. The older door must wait out the doubled interval before it is reopened.
func TestPeerConn_ReopeningWaitsWithoutNewRefusal(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	pc := newClockedPeerConn(t, &now)
	pc.addDoor("1")
	pc.addDoor("2")
	pc.killDoor("1", false)
	pc.killDoor("2", false)

	require.False(t, pc.reopenRefusedDoor(), "reopened right after the refusal")
	now = now.Add(doorReopenInterval)
	require.True(t, pc.reopenRefusedDoor())
	require.Equal(t, "2", pc.pickDoor())

	pc.dropDoor("2")
	require.False(t, pc.reopenRefusedDoor(), "second reopening right after the first")
	now = now.Add(doorReopenInterval)
	require.False(t, pc.reopenRefusedDoor(), "second reopening after one minute")
	now = now.Add(doorReopenInterval)
	require.True(t, pc.reopenRefusedDoor())
	require.Equal(t, "1", pc.pickDoor())
}

// Test flow:
// 1. The newer door is refused, and halfway through the wait the older one is revived and refused.
// 2. The newer door is still reopened a minute after its own refusal.
func TestPeerConn_OlderDoorRefusalKeepsTheReopenWait(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	pc := newClockedPeerConn(t, &now)
	pc.addDoor("1")
	pc.addDoor("2")
	pc.killDoor("2", false)

	now = now.Add(doorReopenInterval / 2)
	pc.reviveDoor("1")
	pc.killDoor("1", false)
	now = now.Add(doorReopenInterval / 2)

	require.True(t, pc.reopenRefusedDoor(), "the older door's refusal restarted the wait")
	require.Equal(t, "2", pc.pickDoor())
}

// Test flow:
// 1. A refusal leaves an older door usable, and that door's client closes a second later.
// 2. In a second round a new door is refused just before the wait for the first ends.
// 3. Either way the reopening waits a full minute from the newest door's refusal, while the host still caches its answer.
func TestPeerConn_ReopenWaitsAMinuteFromTheNewestDoorsRefusal(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	pc := newClockedPeerConn(t, &now)

	pc.addDoor("1")
	pc.addDoor("2")
	pc.killDoor("2", false)
	now = now.Add(time.Second)
	pc.dropDoor("1")
	require.False(t, pc.reopenRefusedDoor(), "reopened a second after the refusal")
	now = now.Add(doorReopenInterval - time.Second)
	require.True(t, pc.reopenRefusedDoor())

	pc.addDoor("3")
	pc.killDoor("3", false)
	now = now.Add(doorReopenInterval - time.Second)
	pc.addDoor("4")
	pc.killDoor("4", false)
	pc.dropDoor("2")
	now = now.Add(time.Second)
	require.False(t, pc.reopenRefusedDoor(), "reopened a second after the refusal")
	now = now.Add(doorReopenInterval - time.Second)
	require.True(t, pc.reopenRefusedDoor())
}

// Test flow:
// 1. Two reopenings of one door have grown the interval, and it is refused again.
// 2. A second client arrives for another held escrow, then the refused escrow leaves and comes back: neither is a new door.
// 3. A new escrow's door arrives and leaves before any Attach, and the wait is one minute again.
func TestPeerConn_NewEscrowDoorResetsReopenInterval(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	pc := newClockedPeerConn(t, &now)
	pc.addDoor("1")
	pc.addDoor("2")
	for range 2 {
		pc.killDoor("1", false)
		now = now.Add(doorReopenIntervalMax)
		require.True(t, pc.reopenRefusedDoor())
	}
	pc.killDoor("1", false)
	now = now.Add(doorReopenInterval)

	pc.addDoor("2")
	require.False(t, pc.reopenRefusedDoor(), "a second client of a held escrow reset the interval")
	pc.dropDoor("1")
	pc.addDoor("1")
	require.False(t, pc.reopenRefusedDoor(), "a refused escrow coming back reset the interval")

	pc.addDoor("3")
	pc.dropDoor("3")
	require.True(t, pc.reopenRefusedDoor(), "a new escrow door kept the grown interval")
}

// Test flow:
// 1. Attach is refused and the door reopened twice, so the interval has grown.
// 2. The host catches up and Attach succeeds, then it refuses the same door again.
// 3. The door is reopened after one minute.
func TestPeerConn_AttachSuccessResetsReopenInterval(t *testing.T) {
	versiond := &fakeVersiond{now: time.Unix(1_800_000_000, 0)}
	pc := NewPeerConn(PeerConnConfig{
		BaseURL: "http://versiond.test", DoorEscrowID: "1", HostAddress: "gonka1success",
		Signer: devtest.MustGenerateKey(t), Now: versiond.clock,
	})
	t.Cleanup(pc.Close)
	pc.http.Transport = handlerTransport{versiond}
	pc.addDoor("1")
	for range 2 {
		_, _, err := pc.attach()
		require.Error(t, err)
		versiond.advance(doorReopenIntervalMax)
		require.True(t, pc.reopenRefusedDoor())
	}

	versiond.live = 1
	_, _, err := pc.attach()
	require.NoError(t, err)

	versiond.live = 0
	_, _, err = pc.attach()
	require.Error(t, err)
	versiond.advance(doorReopenInterval)
	require.True(t, pc.reopenRefusedDoor(), "a successful Attach kept the grown interval")
}

// Test flow:
// 1. The only door is for a settled escrow, and the connection has an HTTP/2 origin to probe.
// 2. The probe's Attach is refused as settled.
// 3. The door is never reopened.
func TestPeerConn_SettledOnH2ProbeIsNeverReopened(t *testing.T) {
	versiond := &fakeVersiond{now: time.Unix(1_800_000_000, 0), settled: 2}
	pc := NewPeerConn(PeerConnConfig{
		BaseURL: "http://h2-settled.test", DialSet: PeerRPCDialSet{H2URL: "http://h2-settled.test"},
		DoorEscrowID: "2", HostAddress: "gonka1h2settled", Signer: devtest.MustGenerateKey(t), Now: versiond.clock,
	})
	t.Cleanup(pc.Close)
	pc.http.Transport = handlerTransport{versiond}
	pc.addDoor("2")

	_, _, err := pc.attach()
	require.Error(t, err)
	require.True(t, pc.origin.usingH2(), "the refusal did not come through the HTTP/2 probe")
	versiond.advance(doorReopenInterval)
	require.False(t, pc.reopenRefusedDoor(), "a settled door was reopened")
}

func newClockedPeerConn(t *testing.T, now *time.Time) *PeerConn {
	pc := NewPeerConn(PeerConnConfig{
		BaseURL: "http://versiond.test", DoorEscrowID: "1", HostAddress: "gonka1clocked",
		Signer: devtest.MustGenerateKey(t), Now: func() time.Time { return *now },
	})
	t.Cleanup(pc.Close)
	return pc
}

// Test flow:
// 1. Attach is refused with a settled or a not-found answer, named by header or only by message.
// 2. Only a settled answer counts as final.
func TestIsSettledDoorError(t *testing.T) {
	refusal := func(message, header string) error {
		return attachRefusal(connect.CodeFailedPrecondition, message, header)
	}
	require.True(t, isSettledDoorError(refusal("x", DevshardErrorEscrowSettled)))
	require.True(t, isSettledDoorError(refusal("escrow settled", "")))
	require.False(t, isSettledDoorError(refusal("escrow is not open on this host", DevshardErrorEscrowNotFound)))
	require.False(t, isSettledDoorError(refusal("escrow is not open on this host", "")))
}
