package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/limits"
)

const (
	refusedLineMessage   = "request refused"
	throttledLineMessage = "gateway limiter turned a request away"
	secretPrompt         = "the-prompt-nobody-may-log"
)

func refusalLines(t *testing.T, live *harness, lines *logcapture.Recorder, message string) []logcapture.Entry {
	t.Helper()
	live.events.Flush()
	var found []logcapture.Entry
	for _, entry := range lines.All() {
		if entry.Msg == message {
			found = append(found, entry)
		}
	}
	return found
}

func requireNoSecretsLogged(t *testing.T, lines *logcapture.Recorder, secrets ...string) {
	t.Helper()
	for _, entry := range lines.All() {
		logged := fmt.Sprint(entry.Fields...)
		for _, secret := range secrets {
			require.NotContains(t, logged, secret, "line %q leaks %q", entry.Msg, secret)
		}
	}
}

// Test flow:
//  1. Open qwen to the admin only.
//  2. POST a chat completion as a client API key, whose request reaches no model.
//  3. Assert the answer is 401 and exactly one `request refused` line carries the key's id, the status and the reason `access_denied`, and no model.
//  4. Assert no line carries the raw key or the prompt.
func TestARequestRefusedForItsCredentialsLogsTheCallersKeyIDAndNeverTheKey(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t, func(c *config.Config) { grantAccess(c, map[string]string{"qwen": config.ModelAccessAdminOnly}) })
	body := fmt.Sprintf(`{"model":"qwen","messages":[{"role":"user","content":%q}]}`, secretPrompt)

	recorder := live.request(t, http.MethodPost, "/v1/chat/completions", body, map[string]string{"Authorization": "Bearer " + clientKey})

	require.Equal(t, http.StatusUnauthorized, recorder.Code, recorder.Body.String())
	refused := refusalLines(t, live, lines, refusedLineMessage)
	require.Len(t, refused, 1)
	require.Equal(t, idOfAPIKey(clientKey), logcapture.Field(refused[0], logkey.APIKeyID))
	require.Equal(t, http.StatusUnauthorized, logcapture.Field(refused[0], logkey.Status))
	require.Equal(t, refusalAccessDenied, logcapture.Field(refused[0], logkey.Reason))
	require.Nil(t, logcapture.Field(refused[0], logkey.Model))
	requireNoSecretsLogged(t, lines, clientKey, secretPrompt)
}

// Test flow:
//  1. Capture the journal's lines.
//  2. POST a chat completion for a model nobody serves as the admin.
//  3. Assert the answer is 400 and one `request refused` line carries the admin caller, the model, the status and the reason `unsupported_model`.
func TestARequestForAModelNobodyServesLogsTheModelAndTheCaller(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t)

	recorder := live.request(t, http.MethodPost, "/v1/chat/completions", `{"model":"not-served","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"Authorization": "Bearer " + adminKey})

	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
	refused := refusalLines(t, live, lines, refusedLineMessage)
	require.Len(t, refused, 1)
	require.Equal(t, callerAdmin, logcapture.Field(refused[0], logkey.APIKeyID))
	require.Equal(t, "not-served", logcapture.Field(refused[0], logkey.Model))
	require.Equal(t, http.StatusBadRequest, logcapture.Field(refused[0], logkey.Status))
	require.Equal(t, refusalUnsupportedModel, logcapture.Field(refused[0], logkey.Reason))
}

// Test flow:
//  1. Capture the journal's lines and POST a chat completion whose messages array is empty, as the admin.
//  2. Assert the answer is a 4xx and one `request refused` line carries the admin caller, the answer's status and the reason `filter_rejected`.
func TestARequestTheFiltersRejectLogsTheCallerAndTheAnswersStatus(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t)

	recorder := live.request(t, http.MethodPost, "/v1/chat/completions", `{"model":"qwen","messages":[]}`, map[string]string{"Authorization": "Bearer " + adminKey})

	require.GreaterOrEqual(t, recorder.Code, http.StatusBadRequest)
	require.Less(t, recorder.Code, http.StatusInternalServerError)
	refused := refusalLines(t, live, lines, refusedLineMessage)
	require.Len(t, refused, 1)
	require.Equal(t, callerAdmin, logcapture.Field(refused[0], logkey.APIKeyID))
	require.Equal(t, recorder.Code, logcapture.Field(refused[0], logkey.Status))
	require.Equal(t, refusalFilterRejected, logcapture.Field(refused[0], logkey.Reason))
}

// Test flow:
//  1. Capture the journal's lines and POST a chat completion of two messages whose body carries an unknown parameter, so a filter rejects it after the structural pass.
//  2. Assert the answer is a 4xx and one `request refused` line carries 2 messages, 9 nodes, 3 members in the widest container and no tools, the counts reached before the refusal.
//  3. Assert no line carries the key, the prompt or the unknown parameter's name.
func TestARefusedRequestLogsTheCountsReachedBeforeTheRefusalAndNeverTheBody(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t)
	body := fmt.Sprintf(`{"model":"qwen","messages":[{"role":"user","content":%q},{"role":"user","content":"x"}],"unknown_parameter_name":1}`, secretPrompt)

	recorder := live.request(t, http.MethodPost, "/v1/chat/completions", body, map[string]string{"Authorization": "Bearer " + clientKey})

	require.GreaterOrEqual(t, recorder.Code, http.StatusBadRequest)
	require.Less(t, recorder.Code, http.StatusInternalServerError)
	refused := refusalLines(t, live, lines, refusedLineMessage)
	require.Len(t, refused, 1)
	require.Equal(t, refusalFilterRejected, logcapture.Field(refused[0], logkey.Reason))
	require.Equal(t, 2, logcapture.Field(refused[0], logkey.Messages))
	require.Equal(t, 9, logcapture.Field(refused[0], logkey.Nodes))
	require.Equal(t, 3, logcapture.Field(refused[0], logkey.MaxMembers))
	require.Equal(t, 0, logcapture.Field(refused[0], logkey.Tools))
	requireNoSecretsLogged(t, lines, clientKey, secretPrompt, "unknown_parameter_name")
}

// Test flow:
//  1. Capture the journal's lines and POST a chat completion that names `qwen` and carries an unknown parameter, so a filter rejects it.
//  2. Assert one `request refused` line carries the reason `filter_rejected` and no `model` field, since the body was rejected before it was normalised.
func TestABodyThatNamesAModelButIsRejectedByAFilterIsLoggedWithoutTheModel(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t)

	recorder := live.request(t, http.MethodPost, "/v1/chat/completions", `{"model":"qwen","messages":[{"role":"user","content":"x"}],"unknown_parameter_name":1}`, map[string]string{"Authorization": "Bearer " + clientKey})

	require.GreaterOrEqual(t, recorder.Code, http.StatusBadRequest)
	refused := refusalLines(t, live, lines, refusedLineMessage)
	require.Len(t, refused, 1)
	require.Equal(t, refusalFilterRejected, logcapture.Field(refused[0], logkey.Reason))
	require.Nil(t, logcapture.Field(refused[0], logkey.Model))
}

// Test flow:
//  1. Make the limiter refuse with `limits.ErrQueuedBytesFull`.
//  2. POST a chat completion as a client API key.
//  3. Assert the answer is 503, and the refusal is written once, as the limiter's own line, with the key's id, the model, the status and the reason `queue_bytes`, and no `request refused` line.
func TestALimiterRefusalIsOneLineThatNamesTheCaller(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t)
	live.limiter.err = limits.ErrQueuedBytesFull

	recorder := live.request(t, http.MethodPost, "/v1/chat/completions", chatBody, map[string]string{"Authorization": "Bearer " + clientKey})

	require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
	throttled := refusalLines(t, live, lines, throttledLineMessage)
	require.Len(t, throttled, 1)
	require.Empty(t, refusalLines(t, live, lines, refusedLineMessage))
	require.Equal(t, idOfAPIKey(clientKey), logcapture.Field(throttled[0], logkey.APIKeyID))
	require.Equal(t, "qwen", logcapture.Field(throttled[0], logkey.Model))
	require.Equal(t, http.StatusServiceUnavailable, logcapture.Field(throttled[0], logkey.Status))
	require.Equal(t, limits.RejectionQueueBytes, logcapture.Field(throttled[0], logkey.Reason))
}

// Test flow:
//  1. Make the limiter fail with a cancelled context, as it does when the client leaves while it waits for a slot.
//  2. POST a chat completion as a client API key.
//  3. Assert the answer is not 200 and no refusal line, limiter line or rejection is recorded.
func TestAClientThatLeavesWhileTheLimiterHoldsItWritesNoRefusalLine(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t)
	live.limiter.err = context.Canceled

	recorder := live.request(t, http.MethodPost, "/v1/chat/completions", chatBody, map[string]string{"Authorization": "Bearer " + clientKey})

	require.NotEqual(t, http.StatusOK, recorder.Code)
	require.Empty(t, refusalLines(t, live, lines, refusedLineMessage))
	require.Empty(t, refusalLines(t, live, lines, throttledLineMessage))
	require.Empty(t, live.rejections.reasons())
}

// Test flow:
//  1. Capture the journal's lines and POST a chat completion the gateway serves.
//  2. Assert the answer is 200 and neither a `request refused` nor a limiter line was written.
func TestAServedRequestWritesNoRefusalLine(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t)

	recorder := live.request(t, http.MethodPost, "/v1/chat/completions", chatBody, map[string]string{"Authorization": "Bearer " + clientKey})

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Empty(t, refusalLines(t, live, lines, refusedLineMessage))
	require.Empty(t, refusalLines(t, live, lines, throttledLineMessage))
}

// Test flow:
//  1. List one error per refusal the request path can write, each also wrapped once.
//  2. Assert `refusalReason` names each, and names an error it does not know `other`.
func TestRefusalReasonNamesEveryRefusalThePathWrites(t *testing.T) {
	cases := map[string]struct {
		err  error
		want string
	}{
		"access denied":       {&AccessDeniedError{Message: "no"}, refusalAccessDenied},
		"caller body share":   {ErrCallerBodyShareFull, refusalBodyShareFull},
		"whole body budget":   {ErrRequestBodiesFull, refusalBodyBudgetFull},
		"media body budget":   {ErrMediaBodiesFull, refusalMediaBudgetFull},
		"caller media share":  {ErrCallerMediaShareFull, refusalMediaShareFull},
		"normalizations full": {ErrNormalizationsFull, refusalNormalizationsFull},
		"body past the cap":   {&http.MaxBytesError{Limit: 1}, refusalBodyTooLarge},
		"filter rejection":    {&filters.RejectError{Status: http.StatusBadRequest, Message: "tools"}, refusalFilterRejected},
		"context length":      {&ContextLengthError{}, refusalContextLength},
		"unsupported model":   {&UnsupportedModelError{Model: "x"}, refusalUnsupportedModel},
		"model unavailable":   {&ModelUnavailableError{Model: "x"}, refusalModelUnavailable},
		"chain blocked":       {&BlockedError{}, refusalChainBlocked},
		"chain snapshot old":  {&ChainStaleError{}, refusalChainStale},
		"too large for host":  {tooLargeForHosts(1), refusalBodyTooLarge},
		"an unknown failure":  {errors.New("unknown"), refusalOther},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, refusalReason(tc.err))
			require.Equal(t, tc.want, refusalReason(fmt.Errorf("wrapped: %w", tc.err)))
		})
	}
}

// Test flow:
//  1. Write a refusal whose error is a cancelled context, as the prompt count returns when the client leaves while it waits for a slot.
//  2. Assert the answer is still written and no refusal line, limiter line or rejection is recorded, since the limiter never saw the request.
func TestAClientThatLeavesBeforeTheLimiterWritesNoRefusalLine(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t)
	recorder := httptest.NewRecorder()

	live.server.refusalWriterFor("request-1", credentials{}).write(recorder, context.Canceled)

	require.NotEqual(t, http.StatusOK, recorder.Code)
	require.Empty(t, refusalLines(t, live, lines, refusedLineMessage))
	require.Empty(t, refusalLines(t, live, lines, throttledLineMessage))
	require.Empty(t, live.rejections.reasons())
}
