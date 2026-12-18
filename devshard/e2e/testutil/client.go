package testutil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

type RawResponse struct {
	StatusCode  int
	ContentType string
	Header      http.Header
	Body        string
	JSON        map[string]any
}

type RawResponseResult struct {
	Response RawResponse
	Err      error
}

func LogRawResponse(t *testing.T, label string, resp RawResponse) {
	t.Helper()
	t.Logf("%s response: status=%d content_type=%q body=%s", label, resp.StatusCode, resp.ContentType, resp.Body)
}

func PostJSON(t *testing.T, client *http.Client, url string, body map[string]any) map[string]any {
	t.Helper()
	resp := PostJSONRaw(t, client, url, body, AdminAPIKey)
	require.Less(t, resp.StatusCode, 300, "POST %s returned %d: %s", url, resp.StatusCode, resp.Body)
	require.NotNil(t, resp.JSON, "response body should be JSON: %s", resp.Body)
	return resp.JSON
}

func PostJSONRaw(t *testing.T, client *http.Client, url string, body map[string]any, bearerToken string) RawResponse {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	return PostRaw(t, client, url, "application/json", data, bearerToken)
}

func PostJSONRawE(client *http.Client, url string, body map[string]any, bearerToken string) (RawResponse, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return RawResponse{}, err
	}
	return PostRawE(client, url, "application/json", data, bearerToken)
}

func PostRaw(t *testing.T, client *http.Client, url, contentType string, body []byte, bearerToken string) RawResponse {
	t.Helper()
	DebugLogf(t, "POST %s request=%s", url, string(body))
	resp, err := PostRawE(client, url, contentType, body, bearerToken)
	require.NoError(t, err)
	DebugLogf(t, "POST %s status=%d response=%s", url, resp.StatusCode, resp.Body)
	return resp
}

func PostRawE(client *http.Client, url, contentType string, body []byte, bearerToken string) (RawResponse, error) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return RawResponse{}, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}

	resp, err := client.Do(req)
	if err != nil {
		return RawResponse{}, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return RawResponse{}, err
	}

	var decoded map[string]any
	if len(bytes.TrimSpace(respBody)) > 0 {
		_ = json.Unmarshal(respBody, &decoded)
	}
	return RawResponse{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Header:      resp.Header,
		Body:        string(respBody),
		JSON:        decoded,
	}, nil
}

// GetRaw reads a URL with an optional bearer token and returns the response unparsed.
func GetRaw(t *testing.T, client *http.Client, url, bearerToken string) RawResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err, "building GET %s", url)
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}

	resp, err := client.Do(req)
	require.NoError(t, err, "GET %s", url)
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err, "reading GET %s", url)
	DebugLogf(t, "GET %s status=%d response=%s", url, resp.StatusCode, string(respBody))

	var decoded map[string]any
	if len(bytes.TrimSpace(respBody)) > 0 {
		_ = json.Unmarshal(respBody, &decoded)
	}
	return RawResponse{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Header:      resp.Header,
		Body:        string(respBody),
		JSON:        decoded,
	}
}

func GetJSON(t *testing.T, client *http.Client, url string) map[string]any {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+AdminAPIKey)
	DebugLogf(t, "GET %s", url)

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	DebugLogf(t, "GET %s status=%d response=%s", url, resp.StatusCode, string(respBody))
	require.Less(t, resp.StatusCode, 300, "GET %s returned %d: %s", url, resp.StatusCode, string(respBody))

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(respBody, &decoded), "response body: %s", string(respBody))
	return decoded
}

func GetJSONArray(t *testing.T, client *http.Client, url string) []any {
	t.Helper()
	decoded, err := getJSONArrayE(client, url)
	require.NoError(t, err)
	DebugLogf(t, "GET %s items=%d", url, len(decoded))
	return decoded
}

func getJSONArrayE(client *http.Client, url string) ([]any, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+AdminAPIKey)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GET %s returned %d: %s", url, resp.StatusCode, string(respBody))
	}
	var decoded []any
	if err := json.Unmarshal(respBody, &decoded); err != nil {
		return nil, fmt.Errorf("decode %s: %w", url, err)
	}
	return decoded, nil
}
