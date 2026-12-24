package rpcserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/storage"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
)

func TestPayloadHandler_ResolvesEscrowOnce(t *testing.T) {
	n := 0
	lookup := countingLookup{core: stubCore{member: true}, n: &n}
	env := newSessionEnvWith(t, lookup, "escrow-1", nil, WithPayloadService(NewPayloadHandler(lookup, func(context.Context, SessionCore, string, *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
		return &rpcpb.GetPayloadResponse{InferenceId: "1"}, nil
	})))
	_, err := env.payload.GetPayload(context.Background(), withSession(
		connect.NewRequest(&rpcpb.GetPayloadRequest{InferenceId: "1"}), env.token))
	require.NoError(t, err)
	require.Equal(t, 1, n, "GetPayload must call SessionServerExisting once")
}

func TestPayloadHandler_GetPayloadResolutionMetrics(t *testing.T) {
	labels := map[string]string{"route": rpcGetPayloadRoute, "status": "ok", "reason": "ok"}
	before := metricCounter(t, "devshard_session_resolution_total", labels)
	lookup := stubLookup{core: stubCore{member: true}}
	env := newSessionEnvWith(t, lookup, "escrow-1", nil, WithPayloadService(NewPayloadHandler(lookup, func(context.Context, SessionCore, string, *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
		return &rpcpb.GetPayloadResponse{InferenceId: "1"}, nil
	})))
	_, err := env.payload.GetPayload(context.Background(), withSession(
		connect.NewRequest(&rpcpb.GetPayloadRequest{InferenceId: "1"}), env.token))
	require.NoError(t, err)
	require.Equal(t, before+1, metricCounter(t, "devshard_session_resolution_total", labels))
}

func TestPayloadHandler_GroupNonMemberRejected(t *testing.T) {
	lookup := stubLookup{core: stubCore{}}
	env := newSessionEnvWith(t, lookup, "escrow-1", nil, WithPayloadService(NewPayloadHandler(lookup, func(context.Context, SessionCore, string, *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
		t.Fatal("serve must not run for a non-member")
		return nil, nil
	})))
	_, err := env.payload.GetPayload(context.Background(), withSession(
		connect.NewRequest(&rpcpb.GetPayloadRequest{InferenceId: "1"}), env.token))
	require.Error(t, err)
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	require.Contains(t, err.Error(), "restricted to group members")
}

func TestPayloadHandler_ExistingSessionSkipsUnbound(t *testing.T) {
	lookup := stubLookup{core: stubCore{member: true}}
	h := NewPayloadHandler(lookup, func(context.Context, SessionCore, string, *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
		return &rpcpb.GetPayloadResponse{InferenceId: "7"}, nil
	})
	h.SetUnboundGetPayload(func(context.Context, string, *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
		t.Fatal("unbound roster must not run when the session exists")
		return nil, nil
	})
	env := newSessionEnvWith(t, lookup, "escrow-1", nil, WithPayloadService(h))
	resp, err := env.payload.GetPayload(context.Background(), withSession(
		connect.NewRequest(&rpcpb.GetPayloadRequest{InferenceId: "7"}), env.token))
	require.NoError(t, err)
	require.Equal(t, "7", resp.Msg.GetInferenceId())
}

func TestPayloadHandler_MissingSessionUsesUnboundRoster(t *testing.T) {
	lookup := stubLookup{err: storage.ErrSessionNotFound}
	h := NewPayloadHandler(lookup, func(context.Context, SessionCore, string, *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
		t.Fatal("bound serve must not run without a session")
		return nil, nil
	})
	h.SetUnboundGetPayload(func(_ context.Context, peer string, req *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
		require.NotEmpty(t, peer)
		return &rpcpb.GetPayloadResponse{InferenceId: req.GetInferenceId()}, nil
	})
	env := newSessionEnvWith(t, lookup, "escrow-1", nil, WithPayloadService(h))
	resp, err := env.payload.GetPayload(context.Background(), withSession(
		connect.NewRequest(&rpcpb.GetPayloadRequest{InferenceId: "9"}), env.token))
	require.NoError(t, err)
	require.Equal(t, "9", resp.Msg.GetInferenceId())
}

// Test flow:
//  1. Hold one opening of a peer, and ask for a second one with the same session.
//  2. Assert the second is refused as a full quota without reaching the host, and that a third goes through once the first has ended.
func TestPayloadHandler_OneOpeningPerPeer(t *testing.T) {
	lookup := stubLookup{core: stubCore{member: true}}
	h := NewPayloadHandler(lookup, nil)
	started, finish := make(chan struct{}, 2), make(chan struct{})
	h.SetOpenVideo(func(_ context.Context, _ SessionCore, _ *rpcpb.OpenVideoRequest, send func([]byte) error) error {
		started <- struct{}{}
		<-finish
		return send([]byte("step"))
	})
	clock := &testClock{t: time.Unix(1_700_000_000, 0)}
	env := startLimitEnv(t, PeerAuthConfig{Now: clock.Now}, lookup, WithPayloadService(h))
	open := func() (string, error) {
		stream, err := env.payload.OpenVideo(t.Context(), withSession(connect.NewRequest(&rpcpb.OpenVideoRequest{InferenceId: 1}), env.token))
		if err != nil {
			return "", err
		}
		defer func() { _ = stream.Close() }()
		var got string
		for stream.Receive() {
			got += string(stream.Msg().GetData())
		}
		return got, stream.Err()
	}
	type opened struct {
		data string
		err  error
	}
	first := make(chan opened, 1)
	go func() {
		data, err := open()
		first <- opened{data, err}
	}()
	<-started

	_, err := open()
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	require.Empty(t, started)

	close(finish)
	require.Equal(t, opened{data: "step"}, <-first)
	clock.Advance(15 * time.Second)
	data, err := open()
	require.NoError(t, err)
	require.Equal(t, "step", data)
}

// Test flow:
//  1. With the default limits and a fake clock, let one peer open and reveal at once, ask again every 15 seconds for a minute, as a checker does that waits, and then ask every second for two minutes.
//  2. Assert the checker is never refused, and the peer that asks every second gets 20 calls a minute.
func TestPayloadHandler_OpenVideoHasItsOwnQuota(t *testing.T) {
	clock := &testClock{t: time.Unix(1_700_000_000, 0)}
	lookup := stubLookup{core: stubCore{member: true}}
	h := NewPayloadHandler(lookup, nil)
	h.SetOpenVideo(func(_ context.Context, _ SessionCore, _ *rpcpb.OpenVideoRequest, send func([]byte) error) error {
		return send([]byte("step"))
	})
	env := startLimitEnv(t, PeerAuthConfig{Now: clock.Now, SessionTTL: time.Hour, Limits: &transport.ChannelLimitConfig{
		MessagesPerMin: transport.DefaultRPCMessagesPerMin, MessagesBurst: transport.DefaultRPCMessagesBurst,
	}}, lookup, WithPayloadService(h))
	open := func() error {
		stream, err := env.payload.OpenVideo(t.Context(), withSession(connect.NewRequest(&rpcpb.OpenVideoRequest{InferenceId: 1}), env.token))
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		for stream.Receive() {
		}
		return stream.Err()
	}

	require.NoError(t, open())
	for range 5 {
		require.NoError(t, open())
		clock.Advance(15 * time.Second)
	}

	served := 0
	for second := range 120 {
		if err := open(); err == nil && second >= 60 {
			served++
		} else if err != nil {
			require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
		}
		clock.Advance(time.Second)
	}
	require.Equal(t, 20, served)
}

// Test flow:
//  1. Ask to open a video as a non-member, and on a host that opens none.
//  2. Assert the first is refused before the host is asked, and the second is unimplemented, which a caller takes for no verdict.
func TestPayloadHandler_OpenVideoRefusals(t *testing.T) {
	for name, refused := range map[string]struct {
		member, isServed bool
		want             connect.Code
	}{
		"non-member": {isServed: true, want: connect.CodePermissionDenied},
		"no videos":  {member: true, want: connect.CodeUnimplemented},
	} {
		t.Run(name, func(t *testing.T) {
			lookup := stubLookup{core: stubCore{member: refused.member}}
			h := NewPayloadHandler(lookup, nil)
			if refused.isServed {
				h.SetOpenVideo(func(context.Context, SessionCore, *rpcpb.OpenVideoRequest, func([]byte) error) error {
					t.Error("the host must not be asked")
					return nil
				})
			}
			env := newSessionEnvWith(t, lookup, "escrow-1", nil, WithPayloadService(h))
			stream, err := env.payload.OpenVideo(t.Context(), withSession(connect.NewRequest(&rpcpb.OpenVideoRequest{InferenceId: 1}), env.token))
			require.NoError(t, err)
			require.False(t, stream.Receive())
			require.Equal(t, refused.want, connect.CodeOf(stream.Err()))
		})
	}
}

// stalledCaller is a connection whose caller reads nothing: a write ends only by its deadline.
type stalledCaller struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
	unbounded bool
}

func (c *stalledCaller) SetWriteDeadline(deadline time.Time) error {
	c.deadlines = append(c.deadlines, deadline)
	return nil
}

func (c *stalledCaller) Write([]byte) (int, error) {
	if len(c.deadlines) == 0 {
		c.unbounded = true
	}
	return 0, os.ErrDeadlineExceeded
}

// Test flow:
//  1. Open a video for a caller that reads nothing.
//  2. Assert the write had a deadline within openVideoTime, that the host learns of the failed piece, and that the connection is left without a deadline.
//  3. Assert the same peer can open again.
func TestPayloadHandler_StalledCallerDoesNotHoldTheOpening(t *testing.T) {
	lookup := stubLookup{core: stubCore{member: true}}
	h := NewPayloadHandler(lookup, nil)
	var sendErr error
	h.SetOpenVideo(func(_ context.Context, _ SessionCore, _ *rpcpb.OpenVideoRequest, send func([]byte) error) error {
		sendErr = send([]byte("step"))
		return sendErr
	})
	env := newSessionEnvWith(t, lookup, "escrow-1", nil, WithPayloadService(h))
	msg, err := proto.Marshal(&rpcpb.OpenVideoRequest{InferenceId: 1})
	require.NoError(t, err)
	body := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg))), msg...)
	req := httptest.NewRequest(http.MethodPost, rpcpbconnect.PayloadServiceOpenVideoProcedure, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/connect+proto")
	SetSessionHeader(req.Header, env.token)
	caller := &stalledCaller{ResponseRecorder: httptest.NewRecorder()}

	start := time.Now()
	env.handler.ServeHTTP(caller, req)
	require.Error(t, sendErr)
	require.False(t, caller.unbounded, "a piece was written without a deadline")
	require.Len(t, caller.deadlines, 2)
	require.WithinRange(t, caller.deadlines[0], start.Add(openVideoTime), time.Now().Add(openVideoTime))
	require.True(t, caller.deadlines[1].IsZero())

	stream, err := env.payload.OpenVideo(t.Context(), withSession(connect.NewRequest(&rpcpb.OpenVideoRequest{InferenceId: 1}), env.token))
	require.NoError(t, err)
	defer func() { _ = stream.Close() }()
	require.True(t, stream.Receive(), stream.Err())
	require.Equal(t, "step", string(stream.Msg().GetData()))
}
