package inference

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/stretchr/testify/require"

	"common/chain"
	"common/httpguard"
	nmgen "common/nodemanager/gen"
	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/cmd/devshardd/session"
	"devshard/cmd/devshardd/video"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/storage"
	"devshard/stub"
	"devshard/transport"
	"devshard/types"
)

const (
	duelEscrow    = "42"
	duelInference = 1
	duelModel     = "Wan-AI/Wan2.2-T2V-A14B-Diffusers"
	duelPrompt    = `{"prompt":"a cat","width":64,"height":64,"seconds":1,"fps":8,"seed":7,"num_inference_steps":40,"max_tokens":1000}`
	duelRequest   = `{"model":"%s","prompt":"a cat","size":"64x64","aspect_ratio":"1:1","seconds":"1","fps":8.0,"seed":7,"num_inference_steps":40}`
	duelTokens    = 32
	goodAnswer    = `{"round":3,"difference":0.01,"novelty":0.9,"part":0.8,"chain":0.01,"reasons":[],"valid":true}`
	badAnswer     = `{"round":3,"difference":0.4,"novelty":0.9,"part":0.8,"chain":0.01,"reasons":["difference 0.4 is above 0.05"],"valid":false}`
)

// videoDuel is one video of an executor's host and the host that checks it, both real, in one process. The ML nodes behind them are fakes. The zero value has two honest sides: executorNode sends whole messages, and checkingNode works as the plugin does and finds pluginAnswer. The host of an old executor has no OpenVideo. With isRequested the host has no credit for the check it drew until the owner requests one.
type videoDuel struct {
	model          string
	changeRecord   func(record string) string
	executorNode   http.HandlerFunc
	isOldExecutor  bool
	checkingNode   http.HandlerFunc
	pluginAnswer   string
	hasNoCallback  bool
	isInvalidVoted bool
	isRequested    bool
}

// checked is what the checking host did with the video. released has the outcome of each ML node it gave back, repeated the answer to the same request after the check.
type checked struct {
	repeated host.OnDemandAnswer
	verdict  *devshardpkg.ValidateResult
	err      error
	votes    []bool
	credits  int
	released []nmgen.ReleaseOutcome
}

// duelBridge is the chain as both hosts see it.
type duelBridge struct {
	bridge.MainnetBridge
	escrow      bridge.EscrowInfo
	executor    string
	executorURL string
}

func (b *duelBridge) GetEscrow(string) (*bridge.EscrowInfo, error) {
	escrow := b.escrow
	return &escrow, nil
}

func (b *duelBridge) VerifyWarmKey(string, string) (bool, error) { return false, nil }

func (b *duelBridge) GetHostInfo(address string) (*bridge.HostInfo, error) {
	if address != b.executor {
		return nil, errors.New("no such host")
	}
	return &bridge.HostInfo{Address: address, URL: b.executorURL}, nil
}

// watchedValidator tells when the host's own validation call has ended, and when its vote is in the mempool.
type watchedValidator struct {
	*Validator
	ended     chan checked
	published chan struct{}
}

func (w *watchedValidator) AllowValidationSubmit(context.Context, string, uint64) error { return nil }

func (w *watchedValidator) ReleaseValidationLease(context.Context, string, uint64) error { return nil }

func (w *watchedValidator) MarkValidationSubmitted(context.Context, string, uint64) error {
	w.published <- struct{}{}
	return nil
}

func (w *watchedValidator) Validate(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
	verdict, err := w.Validator.Validate(ctx, req)
	w.ended <- checked{verdict: verdict, err: err}
	return verdict, err
}

// stepMessage has the plugin's form: the size of a JSON head, the head, and the parts it lists.
func stepMessage(part []byte) []byte {
	head := fmt.Appendf(nil, `{"meta":{"k":3},"sizes":[%d]}`, len(part))
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(len(head))), head...), part...)
}

func isWholeMessage(message []byte) bool {
	if len(message) < 4 {
		return false
	}
	var head struct{ Sizes []int }
	end := 4 + int(binary.BigEndian.Uint32(message))
	return end <= len(message) && json.Unmarshal(message[4:end], &head) == nil && end+head.Sizes[0] == len(message)
}

// playPlugin does what the plugin's validation route does with the executor's answers: a broken transfer is a 502, an unreadable message is a false video.
func playPlugin(w http.ResponseWriter, r *http.Request, answer string) {
	var check struct {
		Commitment  video.Commitment `json:"commitment"`
		ExecutorURL string           `json:"executor_url"`
		Randomness  string           `json:"randomness"`
	}
	_ = json.NewDecoder(r.Body).Decode(&check)
	for _, call := range []struct{ step, body string }{
		{"open", fmt.Sprintf(`{"randomness":%q}`, check.Randomness)},
		{"reveal", fmt.Sprintf(`{"randomness":%q,"answer":"%x"}`, check.Randomness, sha256.Sum256(nil))},
	} {
		response, err := http.Post(check.ExecutorURL+"/v1/videos/committed/"+check.Commitment.ID+"/"+call.step, "application/json", strings.NewReader(call.body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		message, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if !isWholeMessage(message) {
			_, _ = io.WriteString(w, `{"valid":false,"reasons":["the message is not readable"]}`)
			return
		}
	}
	_, _ = io.WriteString(w, answer)
}

func duelStore(t *testing.T) storage.Storage {
	t.Helper()
	store, err := storage.NewSQLite(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// makeRecord lets the executor make the video and returns the record it signs.
func (d videoDuel) makeRecord(t *testing.T, runner *video.Runner, nodeURL string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	answer, err := runner.Generate(ctx, video.Task{EscrowID: duelEscrow, Nonce: duelInference, Model: d.model, Body: []byte(duelPrompt)},
		func(_ context.Context, run func(string) (*http.Response, error)) (*http.Response, error) {
			return run(nodeURL)
		})
	require.NoError(t, err)
	require.EqualValues(t, duelTokens, answer.Tokens)
	if d.changeRecord != nil {
		changed := d.changeRecord(string(answer.Response))
		require.NotEqual(t, string(answer.Response), changed)
		return changed
	}
	return string(answer.Response)
}

func (d videoDuel) run(t *testing.T) checked {
	t.Helper()
	httpguard.SetAllowPrivate(true)
	t.Cleanup(func() { httpguard.SetAllowPrivate(false) })
	if d.model == "" {
		d.model = duelModel
	}
	if d.pluginAnswer == "" {
		d.pluginAnswer = goodAnswer
	}
	if d.executorNode == nil {
		d.executorNode = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(stepMessage([]byte("weights"))) }
	}
	if d.checkingNode == nil {
		d.checkingNode = func(w http.ResponseWriter, r *http.Request) { playPlugin(w, r, d.pluginAnswer) }
	}
	user := testutil.MustGenerateKey(t)
	checking, executor := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	prefix := devshardpkg.VersionedRoutePrefix(testutil.RuntimeTestVersion)
	seen := &duelBridge{executor: executor.Address(), escrow: bridge.EscrowInfo{
		EscrowID: duelEscrow, EpochID: 7, Amount: 100_000, CreatorAddress: user.Address(), TokenPrice: 1, ValidationRate: 10_000,
		Slots: []string{checking.Address(), executor.Address()},
	}}

	makingNode := http.NewServeMux()
	made := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"id":"c0de","status":"completed","request":`+duelRequest+`,"commitment":{"id":"c0de","root":"beef"}}`, d.model)
	}
	makingNode.HandleFunc("POST /v1/videos/committed", made)
	makingNode.HandleFunc("GET /v1/videos/committed/c0de", made)
	makingNode.HandleFunc("GET /v1/videos/committed/c0de/content", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "mp4") })
	makingNode.HandleFunc("POST /v1/videos/committed/c0de/{step}", d.executorNode)
	makingServer := httptest.NewServer(makingNode)
	t.Cleanup(makingServer.Close)
	library, err := video.NewLibrary(t.TempDir())
	require.NoError(t, err)
	runner := video.NewRunner(library, NewNoRedirectClient(0))
	record := d.makeRecord(t, runner, makingServer.URL)

	executorHost := session.NewHostManager(duelStore(t), executor, stub.NewInferenceEngine(), stub.NewValidationEngine(), nil, testutil.RuntimeTestVersion, seen, nil, nil)
	if !d.isOldExecutor {
		executorHost.SetVideoSteps(runner)
	}
	executorWeb := echo.New()
	executorHost.Register(executorWeb.Group(prefix))
	executorServer := httptest.NewServer(executorWeb)
	t.Cleanup(executorServer.Close)
	seen.executorURL = executorServer.URL

	checkingNode := http.NewServeMux()
	checkingNode.HandleFunc("POST /v1/videos/validation", d.checkingNode)
	checkingNodeServer := httptest.NewServer(checkingNode)
	t.Cleanup(checkingNodeServer.Close)
	var released []nmgen.ReleaseOutcome
	engine := newTestEngine(startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return &nmgen.AcquireMLNodeResponse{LockId: "lock", NodeId: "node", Endpoint: checkingNodeServer.URL}, nil
		},
		releaseFunc: func(_ context.Context, req *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
			released = append(released, req.Outcome)
			return &nmgen.ReleaseMLNodeResponse{}, nil
		},
	}), nil, nil)
	engine.validationBudget = newValidationBudget(time.Hour)
	if !d.isRequested {
		engine.earnValidationCredit(t.Context(), d.model)
	}

	validator := NewValidator(seen, nil, engine, new(chain.Phase), testutil.RuntimeTestVersion, fixedChainParams{}, nil, nil, true, TapeOff)
	validator.SetPayloadRPC(checking, transport.ParseRPCEndpoints(transport.EndpointPayload))
	t.Cleanup(validator.ClosePayloadClients)
	validator.fetchPayloads = func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return []byte(duelPrompt), []byte(record), nil
	}
	watched := &watchedValidator{Validator: validator, ended: make(chan checked, 1), published: make(chan struct{}, 1)}
	checkingHost := session.NewHostManager(duelStore(t), checking, stub.NewInferenceEngine(), watched, watched, testutil.RuntimeTestVersion, seen, nil, nil)
	if !d.hasNoCallback {
		relayWeb := echo.New()
		relayWeb.Use(middleware.Recover()) // as the host's own server
		relayServer := httptest.NewServer(relayWeb)
		t.Cleanup(relayServer.Close)
		relay := video.NewRelay(relayServer.URL + prefix)
		relay.Register(relayWeb.Group(prefix))
		validator.UseVideoChecks(VideoChecks{Checker: video.NewChecker(relay, NewNoRedirectClient(0)), Randomness: checkingHost.VideoRandomness, IsInvalidVoted: d.isInvalidVoted})
	}

	promptHash, responseHash := sha256.Sum256([]byte(duelPrompt)), sha256.Sum256([]byte(record))
	diffs := testutil.FinishDiffs(t, user, executor, duelEscrow,
		&types.MsgStartInference{InferenceId: duelInference, PromptHash: promptHash[:], Model: d.model, InputLength: 10, MaxTokens: 1000, StartedAt: 1000},
		&types.MsgFinishInference{ResponseHash: responseHash[:], ServedHash: responseHash[:], OutputTokens: duelTokens, ExecutorSlot: 1})
	var judging *host.Host
	for _, manager := range []*session.HostManager{executorHost, checkingHost} {
		t.Cleanup(manager.WaitRecoveryRepairs)
		t.Cleanup(manager.CloseHosts)
		t.Cleanup(manager.ClosePeerRPC)
		server, err := manager.SessionServer(duelEscrow)
		require.NoError(t, err)
		judging = server.Host()
		_, err = judging.HandleRequest(t.Context(), host.HostRequest{Diffs: diffs})
		require.NoError(t, err)
	}

	if d.isRequested {
		engine.earnValidationCredit(t.Context(), d.model)
		require.Equal(t, host.OnDemandAnswerTaken, judging.RequestValidation(duelInference))
	}
	result := <-watched.ended
	votes := func() (votes []bool) {
		for _, tx := range judging.MempoolTxs() {
			if message := tx.GetValidation(); message != nil {
				votes = append(votes, message.Valid)
			}
		}
		return votes
	}
	if result.err == nil {
		<-watched.published
	}
	judging.Close()
	result.repeated = judging.RequestValidation(duelInference)
	result.votes, result.credits, result.released = votes(), len(engine.validationBudget.credits[d.model]), released
	return result
}

// Test flow:
//  1. Let one host make a video and another check it through the relay, with the plugin finding it right or wrong, or with another step count in the signed record than in the signed prompt, which a host without a callback address does not compare.
//  2. Assert a right one gets a valid vote, and a wrong one an invalid vote only when such votes are switched on.
//  3. Assert the plugin's answer goes into the verdict's details, and each check that reached the ML node took one credit.
func TestAnotherHostChecksAVideo(t *testing.T) {
	fewerSteps := func(record string) string {
		return strings.Replace(record, `"num_inference_steps":40`, `"num_inference_steps":4`, 1)
	}
	for name, testCase := range map[string]struct {
		duel        videoDuel
		wantVotes   []bool
		wantCredits int
		wantDetail  any
	}{
		"right":                       {videoDuel{}, []bool{true}, 0, goodAnswer},
		"right, invalid counts":       {videoDuel{isInvalidVoted: true}, []bool{true}, 0, goodAnswer},
		"wrong":                       {videoDuel{pluginAnswer: badAnswer}, nil, 0, nil},
		"wrong, invalid counts":       {videoDuel{pluginAnswer: badAnswer, isInvalidVoted: true}, []bool{false}, 0, badAnswer},
		"other steps":                 {videoDuel{changeRecord: fewerSteps}, nil, 1, nil},
		"other steps, invalid counts": {videoDuel{changeRecord: fewerSteps, isInvalidVoted: true}, []bool{false}, 1, []string{`the video was made for another "num_inference_steps"`}},
		"other steps, no address":     {videoDuel{changeRecord: fewerSteps, isInvalidVoted: true, hasNoCallback: true}, nil, 1, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got := testCase.duel.run(t)

			require.Equal(t, testCase.wantVotes, got.votes)
			require.Equal(t, testCase.wantCredits, got.credits)
			if testCase.wantVotes == nil {
				require.ErrorIs(t, got.err, devshardpkg.ErrValidationNotComparable)
				return
			}
			require.NoError(t, got.err)
			require.Contains(t, got.verdict.Details, testCase.wantDetail)
		})
	}
}

// Test flow:
//  1. Break the executor's side of a check in each way: it has no record, is busy, breaks off or ends a message early, sends none, or cannot open at all.
//  2. Assert each is an invalid vote with the reason video_not_opened.
func TestAnExecutorThatDoesNotOpenItsVideoIsVotedInvalid(t *testing.T) {
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	whole := stepMessage(bytes.Repeat([]byte("w"), 100_000))
	cutAt := func(step string, isAborted bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.PathValue("step") != step {
				_, _ = w.Write(whole)
				return
			}
			_, _ = w.Write(whole[:50_000])
			if isAborted {
				_ = http.NewResponseController(w).Flush()
				panic(http.ErrAbortHandler)
			}
		}
	}
	for name, duel := range map[string]videoDuel{
		"the opening breaks off":         {executorNode: cutAt("open", true)},
		"the opening ends early":         {executorNode: cutAt("open", false)},
		"the reveal breaks off":          {executorNode: cutAt("reveal", true)},
		"the reveal ends early":          {executorNode: cutAt("reveal", false)},
		"the executor lost the record":   {executorNode: answer(http.StatusNotFound, "")},
		"the opening is no message":      {executorNode: answer(http.StatusOK, "\x00\x00\x00\x02no")},
		"the executor's host opens none": {isOldExecutor: true},
		"the opening is empty":           {executorNode: answer(http.StatusOK, "")},
	} {
		t.Run(name, func(t *testing.T) {
			got := duel.run(t)

			require.NoError(t, got.err)
			require.Equal(t, []bool{false}, got.votes)
			require.Equal(t, videoNotOpenedReason, got.verdict.Reason)
		})
	}
}

// Test flow:
//  1. Break one thing on the way of a check whose video the plugin would call wrong, with invalid votes switched on.
//  2. Assert the check ends without a verdict and the host sends no vote, whatever broke.
//  3. Assert only a checking node that broke itself is given back as failed, and that no second one is asked.
func TestACheckThatBreaksGivesNoVerdict(t *testing.T) {
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	noCommitment := func(record string) string {
		return strings.Replace(record, `"commitment"`, `"other"`, 1)
	}
	brokenNodes := []string{"the node fails", "the node breaks off"}
	for name, duel := range map[string]videoDuel{
		"no plugin on the node":        {checkingNode: answer(http.StatusNotFound, "")},
		"the node fails":               {checkingNode: answer(http.StatusInternalServerError, "")},
		"the node breaks off":          {checkingNode: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		"no verdict in the answer":     {checkingNode: answer(http.StatusOK, `{"reasons":[]}`)},
		"an answer that is no JSON":    {checkingNode: answer(http.StatusOK, `valid`)},
		"a verdict without an opening": {checkingNode: answer(http.StatusOK, badAnswer)},
		"valid without an opening":     {checkingNode: answer(http.StatusOK, goodAnswer)},
		"the record has no commitment": {changeRecord: noCommitment},
		"the model has no limits":      {model: "another-model"},
		"the ML nodes have no address": {hasNoCallback: true},
	} {
		t.Run(name, func(t *testing.T) {
			duel.isInvalidVoted = true
			if duel.pluginAnswer == "" {
				duel.pluginAnswer = badAnswer
			}

			got := duel.run(t)

			require.ErrorIs(t, got.err, devshardpkg.ErrValidationNotComparable)
			require.Nil(t, got.verdict)
			require.Empty(t, got.votes)
			if slices.Contains(brokenNodes, name) {
				require.Equal(t, []nmgen.ReleaseOutcome{nmgen.ReleaseOutcome_TRANSPORT_ERROR}, got.released)
			} else {
				require.NotContains(t, got.released, nmgen.ReleaseOutcome_TRANSPORT_ERROR)
			}
		})
	}
}

// Test flow:
//  1. Let the owner request a validation of a video before the drawn one can start: a right one, a wrong one with invalid votes off and on, and one validation per way to end without a verdict.
//  2. Assert the same votes and the same validation credit as for a drawn validation.
//  3. Repeat the request and assert "already validated" after a vote and "cannot validate" without one, which sends the owner to the next host.
func TestAnOnDemandValidationJudgesAVideoLikeADrawnOne(t *testing.T) {
	notFound := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }
	noCommitment := func(record string) string { return strings.Replace(record, `"commitment"`, `"other"`, 1) }
	for name, testCase := range map[string]struct {
		duel         videoDuel
		wantVotes    []bool
		wantCredits  int
		wantRepeated host.OnDemandAnswer
	}{
		"right":                          {videoDuel{}, []bool{true}, 0, host.OnDemandAnswerAlreadyValidated},
		"wrong":                          {videoDuel{pluginAnswer: badAnswer}, nil, 0, host.OnDemandAnswerCannotValidate},
		"wrong, invalid counts":          {videoDuel{pluginAnswer: badAnswer, isInvalidVoted: true}, []bool{false}, 0, host.OnDemandAnswerAlreadyValidated},
		"the record has no commitment":   {videoDuel{changeRecord: noCommitment}, nil, 1, host.OnDemandAnswerCannotValidate},
		"the executor lost the record":   {videoDuel{executorNode: notFound}, []bool{false}, 0, host.OnDemandAnswerAlreadyValidated},
		"the executor's host opens none": {videoDuel{isOldExecutor: true}, []bool{false}, 0, host.OnDemandAnswerAlreadyValidated},
		"no plugin on the node":          {videoDuel{checkingNode: notFound}, nil, 0, host.OnDemandAnswerCannotValidate},
	} {
		t.Run(name, func(t *testing.T) {
			testCase.duel.isRequested = true

			got := testCase.duel.run(t)

			require.Equal(t, testCase.wantVotes, got.votes)
			require.Equal(t, testCase.wantCredits, got.credits)
			require.Equal(t, testCase.wantRepeated, got.repeated)
		})
	}
}

// Test flow:
//  1. Hold one video's check, and ask the validator for another video and for a text answer.
//  2. Assert the other video is put off before its payload is fetched, and the text answer is not.
func TestAnotherVideoWaitsAndTextDoesNot(t *testing.T) {
	checker := video.NewChecker(video.NewRelay("http://host"), nil)
	holding, release, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	record := fmt.Sprintf(`{"object":"video","request":`+duelRequest+`,"commitment":{"id":"c0de","root":"beef"}}`, duelModel)
	go func() {
		defer close(ended)
		_, _ = checker.Check(t.Context(), video.CheckTask{
			Model: duelModel, Prompt: []byte(duelPrompt), Response: []byte(record), Randomness: []byte{1},
		}, func(context.Context, func(string) (*http.Response, error)) (*http.Response, error) {
			close(holding)
			<-release
			return nil, errors.New("no node")
		})
	}()
	<-holding
	fetched := 0
	validator := &Validator{fetchPayloads: func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		fetched++
		return nil, nil, errors.New("fetched")
	}, phase: new(chain.Phase), tapeMode: TapeOff}
	validator.UseVideoChecks(VideoChecks{Checker: checker})

	_, err := validator.Validate(t.Context(), devshardpkg.ValidateRequest{Model: duelModel})
	require.ErrorIs(t, err, devshardpkg.ErrValidationDeferred)
	require.Zero(t, fetched)
	_, err = validator.Validate(t.Context(), devshardpkg.ValidateRequest{Model: "text"})
	require.ErrorContains(t, err, "fetched")

	close(release)
	<-ended
	require.True(t, validator.CanValidate(duelModel))
}

// Test flow:
//  1. Ask for a check when the random value cannot be read now, and when it will never be there.
//  2. Assert only the second ends the check for good.
func TestAnUnreadableRandomValueIsTriedAgain(t *testing.T) {
	record := fmt.Sprintf(`{"object":"video","status":"completed","request":`+duelRequest+`,"commitment":{"id":"c0de","root":"beef"}}`, duelModel)
	for _, cause := range []error{errors.New("the database is down"), devshardpkg.ErrValidationNotComparable} {
		validator := &Validator{}
		validator.UseVideoChecks(VideoChecks{
			Checker:    video.NewChecker(video.NewRelay("http://host"), nil),
			Randomness: func(string, uint64) ([]byte, error) { return nil, cause },
		})
		_, err := validator.validateVideo(t.Context(), devshardpkg.ValidateRequest{Model: duelModel, OutputTokens: duelTokens}, "1", []byte(duelPrompt), []byte(record))
		require.ErrorIs(t, err, cause)
		require.Equal(t, cause == devshardpkg.ErrValidationNotComparable, errors.Is(err, devshardpkg.ErrValidationNotComparable))
	}
}

// Test flow:
//  1. Classify what the executor's host may answer to an opening.
//  2. Assert only a busy, unconnected or late host is asked again.
func TestOnlyAnUnreadyExecutorIsAskedAgain(t *testing.T) {
	for _, testCase := range []struct {
		err  error
		want bool
	}{
		{connect.NewError(connect.CodeFailedPrecondition, errors.New("not finished here")), true},
		{connect.NewError(connect.CodeResourceExhausted, errors.New("already opening")), true},
		{connect.NewError(connect.CodeUnavailable, errors.New("down")), true},
		{connect.NewError(connect.CodeUnauthenticated, errors.New("token rotated")), true},
		{fmt.Errorf("open video: %w", transport.ErrPeerNotReady), true},
		{connect.NewError(connect.CodeResourceExhausted, errors.New("message size 9 is larger than configured max 8")), false},
		{connect.NewError(connect.CodePermissionDenied, errors.New("another value")), false},
		{connect.NewError(connect.CodeNotFound, errors.New("gone")), false},
		{connect.NewError(connect.CodeUnimplemented, errors.New("old host")), false},
		{connect.NewError(connect.CodeInternal, errors.New("cut")), false},
		{nil, false},
	} {
		require.Equal(t, testCase.want, isExecutorNotReady(testCase.err), "%v", testCase.err)
	}
}
