package video

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing/iotest"
	"time"
)

type mlNode struct {
	createStatus    int
	createBody      string
	statuses        []string
	pollStatus      int
	brokenDownloads int
	downloadTime    time.Duration
	onCreate        func()
	hangsOnDelete   bool

	mu        sync.Mutex
	form      map[string][]string
	creates   int
	polls     int
	downloads int
	deletes   int
}

func (m *mlNode) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := request.Context().Err(); err != nil {
		return nil, err
	}
	recorder := httptest.NewRecorder()
	recorder.Code = http.StatusOK
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case request.Method == http.MethodPost && request.URL.Path == videosPath:
		if err := request.ParseMultipartForm(maxNodeAnswerSize); err != nil {
			return nil, err
		}
		m.creates++
		m.form = request.MultipartForm.Value
		recorder.WriteHeader(m.createStatus)
		_, _ = io.WriteString(recorder, m.createBody)
		if m.onCreate != nil {
			m.onCreate()
		}
	case request.Method == http.MethodDelete:
		m.deletes++
		if m.hangsOnDelete {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
	case strings.HasSuffix(request.URL.Path, contentSuffix):
		m.downloads++
		if m.downloads <= m.brokenDownloads {
			broken := io.MultiReader(strings.NewReader(movie[:3]), iotest.ErrReader(io.ErrUnexpectedEOF))
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(broken)}, nil
		}
		slow := &slowReader{delay: m.downloadTime, content: strings.NewReader(movie)}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(slow)}, nil
	default:
		answer := m.statuses[min(m.polls, len(m.statuses)-1)]
		m.polls++
		if answer == "" {
			recorder.WriteHeader(http.StatusNotFound)
		}
		if answer == nodeRestarting {
			recorder.WriteHeader(http.StatusServiceUnavailable)
		}
		if m.pollStatus != 0 {
			recorder.WriteHeader(m.pollStatus)
		}
		_, _ = io.WriteString(recorder, answer)
	}
	return recorder.Result(), nil
}

type slowReader struct {
	delay   time.Duration
	content io.Reader
}

func (s *slowReader) Read(destination []byte) (int, error) {
	time.Sleep(s.delay)
	s.delay = 0
	return s.content.Read(destination)
}

func scriptedNode(statuses ...string) *mlNode {
	return &mlNode{createStatus: http.StatusOK, createBody: createdVideo, statuses: statuses}
}

func (m *mlNode) counts() (creates, deletes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.creates, m.deletes
}
