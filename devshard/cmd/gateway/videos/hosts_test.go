package videos

import (
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"common/httpguard"

	"devshard/cmd/gateway/store"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/transport"
)

const ownerKeyEnv = "OWNER_KEY"

var hostClock = time.Unix(1_700_000_000, 0)

type oneKey struct{ key *signing.Secp256k1Signer }

func (k oneKey) SignerFor(privateKeyEnv string) (*signing.Secp256k1Signer, error) {
	if privateKeyEnv != ownerKeyEnv {
		return nil, errors.New("no such key")
	}
	return k.key, nil
}

func hostsAt(t *testing.T, answer http.HandlerFunc) (*Hosts, store.VideoRecord) {
	t.Helper()
	previous := httpguard.AllowPrivate()
	httpguard.SetAllowPrivate(true)
	t.Cleanup(func() { httpguard.SetAllowPrivate(previous) })
	owner := testutil.MustGenerateKey(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signature, _ := hex.DecodeString(r.Header.Get(transport.HeaderSignature))
		signedAt, _ := strconv.ParseInt(r.Header.Get(transport.HeaderTimestamp), 10, 64)
		const session = "/devshard/v1/sessions/7"
		target := r.Method + " " + r.URL.Path[len(session):]
		sender, err := transport.VerifyRequest(signing.NewSecp256k1Verifier(), "7", []byte(target), signature, signedAt, hostClock.Unix())
		if err != nil || sender != owner.Address() {
			http.Error(w, "not the owner", http.StatusForbidden)
			return
		}
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	video := store.VideoRecord{EscrowID: "7", Nonce: 42, PrivateKeyEnv: ownerKeyEnv, HostURL: server.URL + "/devshard/v1"}
	return NewHosts(oneKey{owner}, func() time.Time { return hostClock }), video
}

// Test flow:
//  1. Serve a host that checks the owner's signature over the method and the path, and reports a running video, a finished one with progress out of range, one it refused and one it ran out of time for.
//  2. Assert State reads each with its reason, and the progress kept within 0 and 100.
func TestAVideosStateIsReadAsTheEscrowsOwner(t *testing.T) {
	var answer string
	hosts, video := hostsAt(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/devshard/v1/sessions/7/videos/42" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, answer)
	})
	for _, testCase := range []struct {
		answer  string
		want    HostState
		failure store.VideoFailure
	}{
		{`{"status":"in_progress","progress":40}`, HostState{Status: store.VideoInProgress, Progress: 40}, store.VideoFailureGeneration},
		{`{"status":"completed","progress":4000}`, HostState{Status: store.VideoCompleted, Progress: 100}, store.VideoFailureNone},
		{`{"status":"failed","error":{"code":400,"message":"too long"}}`, HostState{Status: store.VideoFailed, Error: &HostFailure{Code: 400, Message: "too long"}}, store.VideoFailureRequestRefused},
		{`{"status":"failed","error":{"code":504,"message":"late"}}`, HostState{Status: store.VideoFailed, Error: &HostFailure{Code: 504, Message: "late"}}, store.VideoFailureTimedOut},
	} {
		answer = testCase.answer
		got, err := hosts.State(t.Context(), video)
		if err != nil {
			t.Errorf("%s: State() = %v", testCase.answer, err)
			continue
		}
		sameError := (got.Error == nil) == (testCase.want.Error == nil) && (got.Error == nil || *got.Error == *testCase.want.Error)
		if got.Status != testCase.want.Status || got.Progress != testCase.want.Progress || !sameError || got.failure() != testCase.failure {
			t.Errorf("%s: State() = %+v, failure %q", testCase.answer, got, got.failure())
		}
	}
}

// Test flow:
//  1. Ask a host for a file by range and read what comes back.
//  2. Assert the host saw the range on the signed content path and the client gets its bytes and headers untouched.
func TestAVideosFileIsReadByRange(t *testing.T) {
	hosts, video := hostsAt(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/devshard/v1/sessions/7/videos/42/content" || r.Header.Get("Range") != "bytes=2-4" {
			t.Errorf("path = %s, range = %q", r.URL.Path, r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 2-4/9")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "mp4")
	})
	answer, err := hosts.Content(t.Context(), video, "bytes=2-4")
	if err != nil {
		t.Fatalf("Content() = %v", err)
	}
	defer func() { _ = answer.Body.Close() }()
	body, err := io.ReadAll(answer.Body)
	if err != nil || string(body) != "mp4" || answer.StatusCode != http.StatusPartialContent || answer.Header.Get("Content-Range") != "bytes 2-4/9" {
		t.Errorf("Content() = %d %q %v, %v", answer.StatusCode, body, answer.Header, err)
	}
}

// Test flow:
//  1. Ask a host for two ranges of a file at once.
//  2. Assert the host is asked for the whole file: its multipart answer would not be a video.
func TestSeveralRangesAreAnsweredWithTheWholeFile(t *testing.T) {
	hosts, video := hostsAt(t, func(w http.ResponseWriter, r *http.Request) {
		if asked := r.Header.Get("Range"); asked != wholeFile {
			t.Errorf("range = %q, want none", asked)
		}
		_, _ = io.WriteString(w, "mp4")
	})
	answer, err := hosts.Content(t.Context(), video, "bytes=0-1,4-5")
	if err != nil || answer.StatusCode != http.StatusOK {
		t.Fatalf("Content() = %v, %v", answer, err)
	}
	_ = answer.Body.Close()
}

// Test flow:
//  1. Have a host answer a deletion that it is done, that it has no such video, that it still makes it, with an error, and with a redirect to another address.
//  2. Assert the first is no error, the next two are named ones, the fourth is an error, and the redirect is not followed.
func TestAHostsRefusalsAreToldApart(t *testing.T) {
	status, visited := http.StatusOK, 0
	hosts, video := hostsAt(t, func(w http.ResponseWriter, r *http.Request) {
		visited++
		if status == http.StatusFound {
			http.Redirect(w, r, "/devshard/v1/sessions/7/videos/43", status)
			return
		}
		w.WriteHeader(status)
	})
	for _, testCase := range []struct {
		status int
		want   error
	}{
		{http.StatusNoContent, nil},
		{http.StatusNotFound, ErrNotOnHost},
		{http.StatusConflict, ErrStillRunning},
		{http.StatusInternalServerError, nil},
		{http.StatusFound, nil},
	} {
		status, visited = testCase.status, 0
		err := hosts.Delete(t.Context(), video)
		isRefused := testCase.status != http.StatusNoContent
		if (err != nil) != isRefused || (testCase.want != nil && !errors.Is(err, testCase.want)) || visited != 1 {
			t.Errorf("status %d: Delete() = %v after %d requests, want %v", testCase.status, err, visited, testCase.want)
		}
	}
}

// Test flow:
//  1. Ask for a video on a loopback address while private addresses are refused.
//  2. Assert the call fails before it reaches the server: a host chooses its own address and must not point the gateway at its network.
func TestAHostOnAPrivateAddressIsNotDialled(t *testing.T) {
	reached := false
	hosts, video := hostsAt(t, func(http.ResponseWriter, *http.Request) { reached = true })
	httpguard.SetAllowPrivate(false)
	if _, err := hosts.State(t.Context(), video); err == nil || reached {
		t.Errorf("State() = %v, reached = %t; want a refusal at the dial", err, reached)
	}
}
