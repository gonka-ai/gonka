package e2e

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/e2e/testutil"
	"devshard/signing"
)

const (
	defaultEscrowID = "1"
	// defaultStandModel is what the committed mock-chain config serves; a test can ask for another.
	defaultStandModel = "stub-model"

	mockChainAlias = "mock-chain"
	mockDapiAlias  = "mock-dapi"
	gatewayName    = "devshard-gateway"
	postgresAlias  = "postgres"
)

type e2eImages struct {
	mockChain string
	mockDapi  string
	host      string
	gateway   string
	postgres  string
}

func signerAddress(t *testing.T, privateKey string) string {
	t.Helper()
	signer, err := signing.SignerFromHex(privateKey)
	require.NoError(t, err)
	return signer.Address()
}

func requireE2EEnabled(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping devshard e2e in -short mode")
	}
	if os.Getenv("DEVSHARD_E2E") != "1" {
		t.Skip("set DEVSHARD_E2E=1 to run Docker-backed devshard e2e tests")
	}
}

// waitNextTrafficSlot waits for the escrow's floor bootstrap to settle, then sends completions, each served by a host other than wantSlot, until wantSlot owns the next traffic nonce. The stand's warm-up probe must be off, or it can take the nonce this positions.
func waitNextTrafficSlot(t *testing.T, client *http.Client, clientURL string, hostCount, wantSlot int) int {
	t.Helper()
	require.Greater(t, hostCount, 0)
	nonce := awaitSettledNonce(t, client, clientURL, uint64(hostCount))
	for range 2 * hostCount {
		if nextSlot := int((nonce + 1) % uint64(hostCount)); nextSlot == wantSlot {
			return nextSlot
		}
		resp := testutil.SendCompletionRaw(t, client, clientURL, "position the next traffic nonce", testutil.AdminAPIKey)
		testutil.RequireOpenAINonStreamingCompletion(t, resp)
		nonce = awaitSettledNonce(t, client, clientURL, nonce+1)
	}
	t.Fatalf("slot %d never owned the next traffic nonce", wantSlot)
	return 0
}

// awaitSettledNonce returns the escrow's latest nonce once it has reached atLeast and held still for settledNonceQuiet, so a bootstrap burst or a request's own diffs have landed.
func awaitSettledNonce(t *testing.T, client *http.Client, clientURL string, atLeast uint64) uint64 {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	last := gatewaySessionNonce(t, client, clientURL)
	stillSince := time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(settledNoncePoll)
		current := gatewaySessionNonce(t, client, clientURL)
		if current != last {
			last, stillSince = current, time.Now()
			continue
		}
		if last >= atLeast && time.Since(stillSince) >= settledNonceQuiet {
			return last
		}
	}
	t.Fatalf("the escrow's nonce did not settle at or above %d, last %d", atLeast, last)
	return 0
}

const (
	settledNoncePoll  = 250 * time.Millisecond
	settledNonceQuiet = 2 * time.Second
)

func requiredImages(t *testing.T) e2eImages {
	t.Helper()
	images := e2eImages{
		mockChain: os.Getenv("DEVSHARD_E2E_MOCK_CHAIN_IMAGE"),
		mockDapi:  os.Getenv("DEVSHARD_E2E_MOCK_DAPI_IMAGE"),
		host:      os.Getenv("DEVSHARD_E2E_HOST_IMAGE"),
		gateway:   os.Getenv("DEVSHARD_E2E_GATEWAY_IMAGE"),
		postgres:  testutil.EnvDefault("DEVSHARD_E2E_POSTGRES_IMAGE", "postgres:18.1-bookworm"),
	}
	var missing []string
	if images.mockChain == "" {
		missing = append(missing, "DEVSHARD_E2E_MOCK_CHAIN_IMAGE")
	}
	if images.mockDapi == "" {
		missing = append(missing, "DEVSHARD_E2E_MOCK_DAPI_IMAGE")
	}
	if images.host == "" {
		missing = append(missing, "DEVSHARD_E2E_HOST_IMAGE")
	}
	if images.gateway == "" {
		missing = append(missing, "DEVSHARD_E2E_GATEWAY_IMAGE")
	}
	if len(missing) > 0 {
		t.Fatalf("DEVSHARD_E2E=1 requires prebuilt e2e images; missing %s", strings.Join(missing, ", "))
	}
	return images
}
