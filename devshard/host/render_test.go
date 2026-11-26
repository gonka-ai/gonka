package host

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContextLimitRecount_Uses2093RenderClient(t *testing.T) {
	var sawTokenize bool
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "tokenize") {
			sawTokenize = true
		}
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/v1/chat/completions/render", r.URL.Path)
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		body = string(raw)
		_, _ = w.Write([]byte(`{"token_ids":[1,2,3]}`))
	}))
	defer srv.Close()

	n, err := (&RenderClient{BaseURL: srv.URL}).CountPrompt(context.Background(), []byte(`{"model":"llama","messages":[],"stream":true,"max_tokens":64,"stream_options":{"include_usage":true}}`))
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.False(t, sawTokenize)
	require.NotContains(t, body, "max_tokens")
	require.NotContains(t, body, "stream")
	require.Contains(t, body, `"model":"llama"`)
}

func TestContextLimitRecount_RenderMatchesEnginePromptTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"token_ids":[4,5,6],"prompt_tokens":99}`))
	}))
	defer srv.Close()
	n, err := (&RenderClient{BaseURL: srv.URL}).CountPrompt(context.Background(), []byte(`{"model":"llama"}`))
	require.NoError(t, err)
	require.Equal(t, 3, n)
}

func TestContextLimitRecount_NoRenderProbe(t *testing.T) {
	var gets, posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			gets++
		case http.MethodPost:
			posts++
		default:
			t.Errorf("method %s", r.Method)
		}
		_, _ = w.Write([]byte(`{"token_ids":[1]}`))
	}))
	defer srv.Close()
	_, err := (&RenderClient{BaseURL: srv.URL}).CountPrompt(context.Background(), []byte(`{"model":"llama"}`))
	require.NoError(t, err)
	require.Equal(t, 1, posts)
	require.Zero(t, gets)
}

func TestContextLimitRecount_RenderStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		target error
	}{
		{http.StatusNotFound, ErrRenderRouteMissing},
		{http.StatusBadRequest, ErrRenderRefused},
		{http.StatusUnprocessableEntity, ErrRenderRefused},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", tc.status)
		}))
		_, err := (&RenderClient{BaseURL: srv.URL}).CountPrompt(context.Background(), []byte(`{"model":"llama"}`))
		require.ErrorIs(t, err, tc.target)
		srv.Close()
	}
}

func TestContextLimitRecount_RenderErrorDoesNotStrike(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()
	_, err := (&RenderClient{BaseURL: srv.URL}).CountPrompt(context.Background(), []byte(`{"model":"llama"}`))
	require.Error(t, err)
}
