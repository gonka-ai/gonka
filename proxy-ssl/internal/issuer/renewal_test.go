package issuer

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gonka/proxy-ssl/internal/config"
)

const (
	testNode  = "proxy"
	testOrder = "order_1"
)

type fakeProvider struct {
	issue func(csr []byte) ([]byte, error)
	calls int
}

func (p *fakeProvider) GetName() string { return "fake" }

func (p *fakeProvider) IssueCertificate(csr []byte, _ []string) ([]byte, error) {
	p.calls++
	return p.issue(csr)
}

// selfSigned answers a CSR with a certificate that expires at notAfter.
func selfSigned(t *testing.T, key *rsa.PrivateKey, notAfter time.Time) func([]byte) ([]byte, error) {
	t.Helper()
	return func(csrBytes []byte) ([]byte, error) {
		csr, err := x509.ParseCertificateRequest(csrBytes)
		if err != nil {
			return nil, err
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1),
			Subject:      csr.Subject,
			DNSNames:     csr.DNSNames,
			NotBefore:    notAfter.Add(-90 * 24 * time.Hour),
			NotAfter:     notAfter,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, csr.PublicKey, key)
		if err != nil {
			return nil, err
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
	}
}

func newTestIssuer(t *testing.T, dir string, provider CertificateProvider) *Issuer {
	t.Helper()
	i := &Issuer{
		config:   &config.Config{CertStoragePath: dir},
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		provider: provider,
		orders:   make(map[string]*Order),
	}
	if err := i.loadOrders(); err != nil {
		t.Fatal(err)
	}
	return i
}

// storeOrder writes an order whose certificate expires in ten days, with its
// key and its current bundle.
func storeOrder(t *testing.T, dir, status string) (*rsa.PrivateKey, time.Time) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(10 * 24 * time.Hour).UTC().Truncate(time.Second)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	for name, data := range map[string][]byte{".key": keyPEM, ".pem": []byte("old bundle")} {
		if err := os.WriteFile(filepath.Join(dir, testOrder+name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	order := &Order{ID: testOrder, NodeID: testNode, FQDNs: []string{"api.example.com"}, Status: status, ExpiresAt: expires}
	if err := newTestIssuer(t, dir, nil).saveOrder(order); err != nil {
		t.Fatal(err)
	}
	return key, expires
}

// waitRenewal returns a copy of the order once no renewal is running.
func waitRenewal(t *testing.T, i *Issuer) Order {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		i.mu.RLock()
		order := *i.orders[testOrder]
		i.mu.RUnlock()
		if order.Status != "renewing" {
			return order
		}
	}
	t.Fatal("the order is still renewing after 10s")
	return Order{}
}

func TestFailedRenewalCanBeRetried(t *testing.T) {
	for name, breakIt := range map[string]func(t *testing.T, dir string, p *fakeProvider) (repair func()){
		"provider error": func(_ *testing.T, _ string, p *fakeProvider) func() {
			issue := p.issue
			p.issue = func([]byte) ([]byte, error) { return nil, errors.New("dns timeout") }
			return func() { p.issue = issue }
		},
		"unreadable key": func(t *testing.T, dir string, _ *fakeProvider) func() {
			path := filepath.Join(dir, testOrder+".key")
			key, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("not a key"), 0o600); err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := os.WriteFile(path, key, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		},
		"missing key": func(t *testing.T, dir string, _ *fakeProvider) func() {
			path := filepath.Join(dir, testOrder+".key")
			if err := os.Rename(path, path+".away"); err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := os.Rename(path+".away", path); err != nil {
					t.Fatal(err)
				}
			}
		},
		"bundle not writable": func(t *testing.T, dir string, _ *fakeProvider) func() {
			path := filepath.Join(dir, testOrder+".pem")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			key, expires := storeOrder(t, dir, "completed")
			renewed := expires.Add(80 * 24 * time.Hour)
			provider := &fakeProvider{issue: selfSigned(t, key, renewed)}
			i := newTestIssuer(t, dir, provider)
			repair := breakIt(t, dir, provider)

			if err := i.RenewCertificate(context.Background(), testNode, testOrder); err != nil {
				t.Fatalf("first renewal: %v", err)
			}
			got := waitRenewal(t, i)
			if got.Status != "failed" || got.LastError == "" || !got.ExpiresAt.Equal(expires) {
				t.Fatalf("after a failed renewal: status %q, last error %q, expires %v; want failed, an error, %v",
					got.Status, got.LastError, got.ExpiresAt, expires)
			}
			if _, err := i.GetCertificateBundle(context.Background(), testNode, testOrder); err == nil {
				t.Fatal("the old bundle must not be served as the result of a failed renewal")
			}

			repair()
			// A restart between the two attempts must not lose the retry.
			i = newTestIssuer(t, dir, provider)
			if err := i.RenewCertificate(context.Background(), testNode, testOrder); err != nil {
				t.Fatalf("retry after a failed renewal: %v", err)
			}
			got = waitRenewal(t, i)
			if got.Status != "completed" || got.LastError != "" || !got.ExpiresAt.Equal(renewed) {
				t.Fatalf("after the retry: status %q, last error %q, expires %v; want completed, none, %v",
					got.Status, got.LastError, got.ExpiresAt, renewed)
			}
		})
	}
}

func TestRenewalInterruptedByRestartCanBeRetried(t *testing.T) {
	dir := t.TempDir()
	key, expires := storeOrder(t, dir, "renewing")
	provider := &fakeProvider{issue: selfSigned(t, key, expires.Add(80*24*time.Hour))}
	i := newTestIssuer(t, dir, provider)
	if err := i.RenewCertificate(context.Background(), testNode, testOrder); err != nil {
		t.Fatalf("renewal after a restart: %v", err)
	}
	if got := waitRenewal(t, i).Status; got != "completed" {
		t.Fatalf("status %q, want completed", got)
	}
}

func TestRenewalIsClaimedBeforeTheRequestReturns(t *testing.T) {
	dir := t.TempDir()
	key, expires := storeOrder(t, dir, "completed")
	release := make(chan struct{})
	issue := selfSigned(t, key, expires.Add(80*24*time.Hour))
	provider := &fakeProvider{issue: func(csr []byte) ([]byte, error) {
		<-release
		return issue(csr)
	}}
	i := newTestIssuer(t, dir, provider)

	if err := i.RenewCertificate(context.Background(), testNode, testOrder); err != nil {
		t.Fatal(err)
	}
	if _, err := i.GetCertificateBundle(context.Background(), testNode, testOrder); err == nil {
		t.Fatal("the old bundle was served while a renewal was running")
	}
	if err := i.RenewCertificate(context.Background(), testNode, testOrder); err == nil {
		t.Fatal("a second renewal started while the first was running")
	}
	close(release)
	waitRenewal(t, i)
	if provider.calls != 1 {
		t.Fatalf("provider was called %d times, want 1", provider.calls)
	}
	bundle, err := i.GetCertificateBundle(context.Background(), testNode, testOrder)
	if err != nil || string(bundle) == "old bundle" {
		t.Fatalf("bundle after the renewal: %q, %v", bundle, err)
	}
}

func TestOrderWithoutCertificateIsNotRenewable(t *testing.T) {
	dir := t.TempDir()
	i := newTestIssuer(t, dir, &fakeProvider{})
	i.orders[testOrder] = &Order{ID: testOrder, NodeID: testNode, Status: "failed"}
	if err := i.RenewCertificate(context.Background(), testNode, testOrder); err == nil {
		t.Fatal("an order that never got a certificate was renewed")
	}
}
