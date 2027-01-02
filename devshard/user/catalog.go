package user

import (
	"context"
	"net/http"
	"strings"
	"time"

	"common/httpguard"
	"devshard/logging"
)

const catalogWaitTick = time.Second

// SSRF guard: the probed URL is host-controlled. See devshard/docs/user-session.md, "Admission-free paths".
var catalogProbeClient = newCatalogProbeClient()

func newCatalogProbeClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = httpguard.NewDialer().DialContext
	return &http.Client{Timeout: 5 * time.Second, Transport: transport}
}

type catalogHealthzSource interface {
	CatalogHealthzURL() string
}

// See devshard/docs/user-session.md, "Admission-free paths".
// See devshard/docs/user-session.md, "Diagnostics and other entry points".
func (s *Session) WaitRouterCatalog(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client := catalogProbeClient
	urls, pending := s.catalogHealthzURLs()
	if len(urls) == 0 && !pending {
		return nil
	}
	if probeRouterCatalog(client, urls) == catalogProbeAdmitted {
		return nil
	}
	logging.Debug("waiting for router catalog", "subsystem", "heightsync",
		"escrow", s.escrowID, "urls", strings.Join(urls, ","))
	ticker := time.NewTicker(catalogWaitTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			urls, pending = s.catalogHealthzURLs()
			if len(urls) == 0 && !pending {
				return nil
			}
			if probeRouterCatalog(client, urls) == catalogProbeAdmitted {
				logging.Debug("router catalog admitted", "subsystem", "heightsync",
					"escrow", s.escrowID)
				return nil
			}
		}
	}
}

func (s *Session) catalogHealthzURLs() (urls []string, pending bool) {
	s.mu.Lock()
	clients := append([]HostClient(nil), s.clients...)
	s.mu.Unlock()
	seen := make(map[string]struct{}, len(clients))
	for _, c := range clients {
		if lazy, ok := c.(*lazyHostClient); ok {
			lazy.lazy.Start()
			if lazy.built() == nil {
				pending = true
			}
		}
		src, ok := c.(catalogHealthzSource)
		if !ok {
			continue
		}
		u := strings.TrimSpace(src.CatalogHealthzURL())
		if u == "" {
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		urls = append(urls, u)
	}
	return urls, pending
}

type catalogProbe int

const (
	catalogProbeWait catalogProbe = iota
	catalogProbeAdmitted
)

func probeRouterCatalog(client *http.Client, urls []string) catalogProbe {
	if len(urls) == 0 {
		return catalogProbeWait
	}
	for _, u := range urls {
		code, err := httpStatus(client, u)
		if err == nil && code == http.StatusOK {
			return catalogProbeAdmitted
		}
	}
	return catalogProbeWait
}

func httpStatus(client *http.Client, rawURL string) (int, error) {
	resp, err := client.Get(rawURL)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}
