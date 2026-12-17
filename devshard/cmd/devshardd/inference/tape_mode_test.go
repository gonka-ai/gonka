package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	devshardpkg "devshard"
)

type processedChainParams struct{ stubChainParams }

func (processedChainParams) LogprobsMode() string { return "processed_logprobs" }

// The replay uses the stored log probabilities unless the test supplies a replacement.
type tapeModeEngine struct {
	model   string
	stored  []byte
	replay  []byte
	replays int
}

func tapeModeAnswer(own, rival float64) []byte {
	positions := make([]interface{}, 64)
	for i := range positions {
		alternatives := []interface{}{
			map[string]interface{}{"token": "5", "logprob": own},
			map[string]interface{}{"token": "6", "logprob": rival},
		}
		positions[i] = map[string]interface{}{"token": "5", "logprob": own, "top_logprobs": alternatives}
	}
	answer, _ := json.Marshal(map[string]interface{}{"id": "test", "object": "chat.completion",
		"choices": []interface{}{map[string]interface{}{"index": 0, "finish_reason": "length",
			"message":  map[string]interface{}{"role": "assistant", "content": "x"},
			"logprobs": map[string]interface{}{"content": positions}}},
		"usage": map[string]interface{}{"prompt_tokens": 3, "completion_tokens": 64, "total_tokens": 67}})
	return answer
}

func newTapeModeEngine(rival float64) *tapeModeEngine {
	return &tapeModeEngine{model: "Qwen/Qwen3-0.6B", stored: tapeModeAnswer(-0.5, rival)}
}

func (e *tapeModeEngine) fetch(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
	prompt := `{"model":"` + e.model + `","messages":[{"role":"user","content":"hi"}],"max_tokens":64}`
	return []byte(prompt), e.stored, nil
}

func (e *tapeModeEngine) executeML(_ context.Context, _, _ string, body []byte) (*http.Response, error) {
	if !strings.Contains(string(body), "enforced_tokens") {
		return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(bytes.NewReader(nil))}, nil
	}
	e.replays++
	replay := e.stored
	if e.replay != nil {
		replay = e.replay
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(replay))}, nil
}

func tapeModeValidator(mode string, engine *tapeModeEngine) (*Validator, devshardpkg.ValidateRequest) {
	v := newFaultTestValidator(10, true, engine.fetch, engine.executeML, nil)
	v.chainParams = processedChainParams{}
	v.tapeMode = mode
	req := faultReq(10)
	req.Model = engine.model
	req.InputTokens, req.OutputTokens = 3, 64
	return v, req
}

const (
	offTheTape = -0.6
	onTheTape  = -30
)

func TestValidator_TapeVoteCastsTheVote(t *testing.T) {
	engine := newTapeModeEngine(offTheTape)
	v, req := tapeModeValidator(TapeVote, engine)
	v.SetTapeChain(&tapeModeChain{}) // The model uses its built-in flip rate.
	verdict, err := v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.False(t, verdict.Valid)
	require.Equal(t, "tape_fail", verdict.Reason)
	require.Equal(t, 1, engine.replays)

	for mode, valid := range map[string]bool{TapeShadow: false, TapeVote: true} {
		rejected := &tapeModeEngine{model: "Qwen/Qwen3-0.6B", stored: tapeModeAnswer(-9, -0.001), replay: tapeModeAnswer(-0.5, onTheTape)}
		v, req = tapeModeValidator(mode, rejected)
		verdict, err = v.Validate(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, valid, verdict.Valid, mode)
		require.Empty(t, verdict.Reason, mode)
	}
}

func TestValidator_TapeVoteDoesNotOverturnAnInflatedTokenCount(t *testing.T) {
	engine := newTapeModeEngine(onTheTape)
	v, req := tapeModeValidator(TapeVote, engine)
	req.OutputTokens = 640
	verdict, err := v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.False(t, verdict.Valid)
	require.Empty(t, verdict.Reason)

	v, req = tapeModeValidator(TapeVote, engine)
	verdict, err = v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.True(t, verdict.Valid)
}

func TestValidator_TapeSettingsJudgeAModelOutsideTheTables(t *testing.T) {
	engine := newTapeModeEngine(offTheTape)
	engine.model = "other/model"
	v, req := tapeModeValidator(TapeVote, engine)
	v.SetTapeChain(&tapeModeChain{})
	v.SetTapeSettings(TapeSettings{"other/model": {FlipRate: 0.05}})
	verdict, err := v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.False(t, verdict.Valid)
	require.Equal(t, "tape_fail", verdict.Reason)
}

type tapeModeChain struct {
	flipRate float64
	failures int
	reads    int
}

func (c *tapeModeChain) GetTapeModel(uint64, string) (float64, float64, error) {
	c.reads++
	if c.reads <= c.failures {
		return 0, 0, errors.New("chain unavailable")
	}
	return c.flipRate, 0, nil
}

// Check the epoch cache and operator overrides for a model without built-in defaults.
func TestValidator_TapeChainJudgesAModelOutsideTheTables(t *testing.T) {
	engine := newTapeModeEngine(offTheTape)
	engine.model = "other/model"
	chain := &tapeModeChain{flipRate: 0.05}
	v, req := tapeModeValidator(TapeVote, engine)
	v.SetTapeChain(chain)
	verdict, err := v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "tape_fail", verdict.Reason)
	settings, err := v.tapeSettingsOf(resolveValidationEpoch(v.phase, req.EpochID), req.Model)
	require.NoError(t, err)
	require.Equal(t, 0.05, settings[req.Model].FlipRate)
	require.Equal(t, 1, chain.reads)

	v, req = tapeModeValidator(TapeVote, engine)
	v.SetTapeChain(chain)
	v.SetTapeSettings(TapeSettings{"other/model": {FlipRate: 0.9}})
	verdict, err = v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.True(t, verdict.Valid)
}

// Only vote mode requires a successful snapshot lookup after the retry.
func TestValidator_TapeChainReadFailureDefersTheVote(t *testing.T) {
	engine := newTapeModeEngine(offTheTape)
	engine.model = "other/model"
	v, req := tapeModeValidator(TapeVote, engine)
	v.SetTapeChain(&tapeModeChain{flipRate: 0.05, failures: 1})
	verdict, err := v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "tape_fail", verdict.Reason)

	engine = newTapeModeEngine(offTheTape)
	engine.model = "other/model"
	v, req = tapeModeValidator(TapeVote, engine)
	v.SetTapeChain(&tapeModeChain{flipRate: 0.05, failures: 2})
	_, err = v.Validate(context.Background(), req)
	require.ErrorIs(t, err, devshardpkg.ErrValidationDeferred)
	require.Zero(t, engine.replays)

	v, req = tapeModeValidator(TapeShadow, engine)
	v.SetTapeChain(&tapeModeChain{flipRate: 0.05, failures: 2})
	verdict, err = v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.True(t, verdict.Valid)
}

func TestValidator_TapeVoteKeepsTheVoteOfWhatItCannotJudge(t *testing.T) {
	engine := newTapeModeEngine(offTheTape)
	engine.model = "other/model"
	v, req := tapeModeValidator(TapeVote, engine)
	verdict, err := v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.True(t, verdict.Valid)

	rejected := &tapeModeEngine{model: "other/model", stored: tapeModeAnswer(-9, -0.001), replay: tapeModeAnswer(-0.5, onTheTape)}
	v, req = tapeModeValidator(TapeVote, rejected)
	verdict, err = v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.False(t, verdict.Valid)
}

func TestValidator_TapeShadowDoesNotChangeTheVote(t *testing.T) {
	engine := newTapeModeEngine(offTheTape)
	v, req := tapeModeValidator(TapeShadow, engine)
	verdict, err := v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.True(t, verdict.Valid)
	require.Empty(t, verdict.Reason)
	require.Equal(t, 1, engine.replays)
}

func TestValidator_TapeOffIsTheLogprobComparisonAlone(t *testing.T) {
	engine := newTapeModeEngine(offTheTape)
	v, req := tapeModeValidator(TapeOff, engine)
	verdict, err := v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.True(t, verdict.Valid)
}
