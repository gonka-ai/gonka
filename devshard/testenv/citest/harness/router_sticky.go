package harness

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"devshard/testenv/config"

	"github.com/stretchr/testify/require"
)

const StickyUpstreamHeader = "X-Upstream-Addr"

func FindDistinctStickySessions(t *testing.T, client *http.Client, routerHTTP, version string) (sessionA, upstreamA, sessionB, upstreamB string) {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	sessionA = "citest-failover-session-a"
	urlA := RouterSessionURL(routerHTTP, version, sessionA, "/healthz")
	upstreamA = RequireResponseHeader(t, client, urlA, StickyUpstreamHeader)

	for n := 0; n < 64; n++ {
		candidate := fmt.Sprintf("citest-failover-%d", n)
		if candidate == sessionA {
			continue
		}
		urlB := RouterSessionURL(routerHTTP, version, candidate, "/healthz")
		got, err := GetResponseHeader(client, urlB, StickyUpstreamHeader)
		if err != nil {
			t.Fatalf("probe session %q: %v", candidate, err)
		}
		if got != "" && got != upstreamA {
			return sessionA, upstreamA, candidate, got
		}
	}
	t.Fatalf("could not find a second sticky upstream distinct from %q", upstreamA)
	return "", "", "", ""
}

func WaitDistinctStickySessions(t *testing.T, client *http.Client, routerHTTP, version string, timeout time.Duration) (sessionA, upstreamA, sessionB, upstreamB string) {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	var a, ua, b, ub string
	ok := AssertEventually(t, timeout, time.Second, func() bool {
		a = "citest-failover-session-a"
		gotA, err := GetResponseHeader(client, RouterSessionURL(routerHTTP, version, a, "/healthz"), StickyUpstreamHeader)
		if err != nil || gotA == "" {
			return false
		}
		ua = gotA
		for n := 0; n < 64; n++ {
			candidate := fmt.Sprintf("citest-failover-%d", n)
			got, err := GetResponseHeader(client, RouterSessionURL(routerHTTP, version, candidate, "/healthz"), StickyUpstreamHeader)
			if err != nil || got == "" || got == ua {
				continue
			}
			b, ub = candidate, got
			return true
		}
		return false
	})
	require.True(t, ok, "could not find two sticky upstreams for %s within %s (first=%q)", version, timeout, ua)
	return a, ua, b, ub
}

func OtherStickyUpstream(primary, a, b string) string {
	primary = strings.TrimSpace(primary)
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	switch {
	case primary == a && a != b:
		return b
	case primary == b && a != b:
		return a
	default:
		return ""
	}
}

func HostIDForUpstream(cfg *config.File, upstreamAddr string) string {
	if cfg == nil {
		return ""
	}
	host := strings.TrimSpace(upstreamAddr)
	if i := strings.Index(host, ":"); i >= 0 {
		host = host[:i]
	}
	for _, h := range cfg.Hosts {
		if h.IP == host {
			return h.ID
		}
	}
	return ""
}

func RequireGETStatusIn(t *testing.T, client *http.Client, url string, allowed ...int) int {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	resp, err := client.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	for _, code := range allowed {
		if resp.StatusCode == code {
			return resp.StatusCode
		}
	}
	t.Fatalf("GET %s: status %d not in %v", url, resp.StatusCode, allowed)
	return resp.StatusCode
}

func RequireGETNotGatewayError(t *testing.T, client *http.Client, url, wantUpstream string) {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	resp, err := client.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.NotEqual(t, http.StatusBadGateway, resp.StatusCode,
		"expected live upstream, got 502 from %s", url)
	require.NotEqual(t, http.StatusServiceUnavailable, resp.StatusCode,
		"expected live upstream, got 503 from %s", url)
	got := resp.Header.Get(StickyUpstreamHeader)
	require.Equal(t, wantUpstream, got, "sticky upstream changed for %s", url)
}

func WaitStickyFailoverToSurvivor(t *testing.T, client *http.Client, url, stoppedUpstream, survivorUpstream string, wait time.Duration) {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	ok := AssertEventually(t, wait, time.Second, func() bool {
		resp, err := client.Get(url)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable {
			return false
		}
		upstream := resp.Header.Get(StickyUpstreamHeader)
		return upstreamContains(upstream, survivorUpstream) && !upstreamOnly(upstream, stoppedUpstream)
	})
	require.True(t, ok,
		"session on stopped upstream %s did not failover to survivor %s within %s",
		stoppedUpstream, survivorUpstream, wait)
}

func upstreamContains(header, addr string) bool {
	for _, part := range strings.Split(header, ",") {
		if strings.TrimSpace(part) == addr {
			return true
		}
	}
	return false
}

func upstreamOnly(header, addr string) bool {
	parts := strings.Split(header, ",")
	if len(parts) != 1 {
		return false
	}
	return strings.TrimSpace(parts[0]) == addr
}
