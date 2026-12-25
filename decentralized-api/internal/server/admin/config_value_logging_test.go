package admin

import (
	"bytes"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"decentralized-api/apiconfig"
	"decentralized-api/cosmosclient"
	"decentralized-api/internal/seed"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Build a server whose recorder signs with fixed bytes, so the generated seed is known.
// 2. Capture the log and request a recovery: for a custom epoch, then for a claimed previous epoch with no stored seed.
// 3. Recover from the panic of the custom epoch case: the handler casts the recorder to the concrete client after its last log line under test.
// 4. Every expected line is written, and none contains the generated seed.
func TestClaimRewardRecoverDoesNotLogSeed(t *testing.T) {
	for name, testCase := range map[string]struct {
		body     string
		messages []string
	}{
		"custom epoch":   {`{"epoch_index": 7007}`, []string{"Generated seed for custom epoch", "Starting manual reward recovery"}},
		"previous epoch": {`{}`, []string{"Generated seed for previous epoch"}},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := &cosmosclient.MockCosmosMessageClient{}
			recorder.On("SignBytes", mock.Anything).Return([]byte("test-signature"), nil)
			generatedSeed, err := seed.CreateSeedForEpoch(recorder, 7007)
			require.NoError(t, err)
			manager := &apiconfig.ConfigManager{}
			require.NoError(t, manager.SetPreviousSeed(apiconfig.SeedInfo{EpochIndex: 7007, Claimed: true}))
			server := &Server{recorder: recorder, configManager: manager}
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(testCase.body))
			request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)

			logs := captureLogs(t)
			func() {
				defer func() { _ = recover() }()
				_ = server.postClaimRewardRecover(echo.New().NewContext(request, httptest.NewRecorder()))
			}()

			for _, message := range testCase.messages {
				line := lineContaining(logs.String(), message)
				require.Contains(t, line, "epochIndex=7007")
				if strings.Contains(line, strconv.FormatInt(generatedSeed, 10)) {
					t.Errorf("%q logs the seed", message)
				}
			}
		})
	}
}

// lineContaining returns the first line of text that contains the message, or an empty string.
func lineContaining(text, message string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, message) {
			return line
		}
	}
	return ""
}

// captureLogs sends slog output to a buffer until the test ends. slog.SetDefault also redirects the standard log package, so that is restored as well.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	return &logs
}
