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
	createTime     time.Duration
	createErrors   []error
	createStatuses []int
	createBody     string
	// ask answers the question number count about the video; nil answers that it is made of madeCat.
	ask             func(request *http.Request, count int) (*http.Response, error)
	madeRequest     string
	asks            int
	hangsDownload   bool
	downloadStatus  int
	brokenDownloads int
	downloadTime    time.Duration
	onCreate        func()

	mu        sync.Mutex
	form      map[string][]string
	endpoints []string
	downloads []string
}

func (m *mlNode) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := request.Context().Err(); err != nil {
		return nil, err
	}
	if request.Method == http.MethodPost && request.URL.Path == committedPath {
		return m.create(request)
	}
	if request.Method == http.MethodGet && !strings.HasSuffix(request.URL.Path, contentSuffix) {
		return m.question(request)
	}
	return m.download(request)
}

func (m *mlNode) create(request *http.Request) (*http.Response, error) {
	if err := request.ParseMultipartForm(maxRecordSize); err != nil {
		return nil, err
	}
	m.mu.Lock()
	attempt := len(m.endpoints)
	m.endpoints = append(m.endpoints, "http://"+request.URL.Host)
	m.form = request.MultipartForm.Value
	m.mu.Unlock()
	if m.onCreate != nil {
		m.onCreate()
	}
	select {
	case <-request.Context().Done():
		return nil, request.Context().Err()
	case <-time.After(m.createTime):
	}
	if attempt < len(m.createErrors) && m.createErrors[attempt] != nil {
		return nil, m.createErrors[attempt]
	}
	status, body := http.StatusAccepted, m.createBody
	if attempt < len(m.createStatuses) {
		status = m.createStatuses[attempt]
	}
	if body == "" && status == http.StatusAccepted {
		body = `{"id":"c0de","status":"queued","created_at":1798128368,"request":` + madeCat + `}`
	}
	return jsonAnswer(status, body)
}

func (m *mlNode) question(request *http.Request) (*http.Response, error) {
	m.mu.Lock()
	count := m.asks
	m.asks++
	m.mu.Unlock()
	if m.ask != nil {
		return m.ask(request, count)
	}
	made := m.madeRequest
	if made == "" {
		made = madeCat
	}
	return jsonAnswer(http.StatusOK, madeAnswer(made))
}

func jsonAnswer(status int, body string) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	recorder.WriteHeader(status)
	_, _ = io.WriteString(recorder, body)
	return recorder.Result(), nil
}

func hang(request *http.Request) error {
	<-request.Context().Done()
	return request.Context().Err()
}

func (m *mlNode) download(request *http.Request) (*http.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.downloads = append(m.downloads, request.Method+" "+request.URL.String())
	if m.hangsDownload {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(hang(request)))}, nil
	}
	if m.downloadStatus != 0 {
		return &http.Response{StatusCode: m.downloadStatus, Body: http.NoBody}, nil
	}
	if len(m.downloads) <= m.brokenDownloads {
		broken := io.MultiReader(strings.NewReader(movie[:3]), iotest.ErrReader(io.ErrUnexpectedEOF))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(broken)}, nil
	}
	slow := &slowReader{delay: m.downloadTime, content: strings.NewReader(movie)}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(slow)}, nil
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

func finishingNode() *mlNode {
	return &mlNode{}
}

func madeAnswer(request string) string {
	return `{"id":"c0de","status":"completed","created_at":1798128368,"request":` + request + `,"commitment":{"id":"c0de","root":"beef"},"seconds":186.2}`
}

func (m *mlNode) creates() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.endpoints
}
