package video

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	videosPath = "/v1/videos"

	nodeCallTimeout   = time.Minute
	nodeDeleteTimeout = 10 * time.Second
	maxNodeAnswerSize = 1 << 20
	maxVideoSize      = 512 << 20
	maxMessageLength  = 500
)

var (
	errVideoGone     = errors.New("the ML node does not know the video")
	errVideoTooLarge = errors.New("the video is larger than a host keeps")
	errVideoEmpty    = errors.New("the ML node returned an empty video")
)

// node is the ML node's video API: create a job, poll it, download the file, delete the job.
type node struct {
	client   *http.Client
	endpoint string
}

type nodeJob struct {
	ID       string `json:"id"`
	Status   Status `json:"status"`
	Progress int    `json:"progress"`
	Error    *struct {
		Message string `json:"message"`
	} `json:"error"`
	httpStatus int
}

// create returns the raw response, so the caller's node rotation can judge its status.
func (n node) create(ctx context.Context, request Request) (*http.Response, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, field := range request.formFields() {
		if err := form.WriteField(field[0], field[1]); err != nil {
			return nil, fmt.Errorf("encode video request: %w", err)
		}
	}
	if err := form.Close(); err != nil {
		return nil, fmt.Errorf("encode video request: %w", err)
	}
	return n.call(ctx, http.MethodPost, videosPath, form.FormDataContentType(), &body)
}

func (r Request) formFields() [][2]string {
	fields := [][2]string{
		{"model", r.Model},
		{"prompt", r.Prompt},
		{"size", fmt.Sprintf("%dx%d", r.Width, r.Height)},
		{"aspect_ratio", r.closestAspectRatio()},
		{"seconds", strconv.FormatUint(r.Seconds, 10)},
		{"fps", strconv.FormatUint(r.FPS, 10)},
	}
	if r.NegativePrompt != "" {
		fields = append(fields, [2]string{"negative_prompt", r.NegativePrompt})
	}
	if r.NumInferenceSteps != nil {
		fields = append(fields, [2]string{"num_inference_steps", strconv.FormatUint(*r.NumInferenceSteps, 10)})
	}
	if r.GuidanceScale != nil {
		fields = append(fields, [2]string{"guidance_scale", strconv.FormatFloat(*r.GuidanceScale, 'g', -1, 64)})
	}
	if r.Seed != nil {
		fields = append(fields, [2]string{"seed", strconv.FormatInt(*r.Seed, 10)})
	}
	return fields
}

// status reads a failed job from an error answer too: vLLM-Omni sends it with the failure's own 4xx or 5xx status.
func (n node) status(ctx context.Context, videoID string) (nodeJob, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeCallTimeout)
	defer cancel()
	response, err := n.call(ctx, http.MethodGet, videoPath(videoID), "", nil)
	if err != nil {
		return nodeJob{}, fmt.Errorf("ask for the video's status: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return nodeJob{}, errVideoGone
	}
	job, err := readNodeJob(response.Body)
	if response.StatusCode != http.StatusOK && (err != nil || job.Status != StatusFailed) {
		return nodeJob{}, fmt.Errorf("ask for the video's status: the ML node answered %d", response.StatusCode)
	}
	job.httpStatus = response.StatusCode
	return job, err
}

func (n node) download(ctx context.Context, videoID string, destination io.Writer) (int64, error) {
	response, err := n.call(ctx, http.MethodGet, videoPath(videoID)+contentSuffix, "", nil)
	if err != nil {
		return 0, fmt.Errorf("download the video: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return 0, errVideoGone
	}
	if response.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download the video: the ML node answered %d", response.StatusCode)
	}
	size, err := io.Copy(destination, io.LimitReader(response.Body, maxVideoSize+1))
	switch {
	case err != nil:
		return 0, fmt.Errorf("download the video: %w", err)
	case size == 0:
		return 0, errVideoEmpty
	case size > maxVideoSize:
		return 0, errVideoTooLarge
	}
	return size, nil
}

// remove has a shorter limit than the other calls: it runs in the minute the host keeps to sign the finish.
func (n node) remove(ctx context.Context, videoID string) error {
	ctx, cancel := context.WithTimeout(ctx, nodeDeleteTimeout)
	defer cancel()
	response, err := n.call(ctx, http.MethodDelete, videoPath(videoID), "", nil)
	if err != nil {
		return fmt.Errorf("delete the video from the ML node: %w", err)
	}
	return response.Body.Close()
}

func (n node) call(ctx context.Context, method, path, contentType string, body io.Reader) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, n.endpoint+path, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	return n.client.Do(request)
}

func videoPath(videoID string) string {
	return videosPath + "/" + url.PathEscape(videoID)
}

func readNodeJob(body io.Reader) (nodeJob, error) {
	var job nodeJob
	if err := json.NewDecoder(io.LimitReader(body, maxNodeAnswerSize)).Decode(&job); err != nil {
		return nodeJob{}, fmt.Errorf("read the ML node's video job: %w", err)
	}
	return job, nil
}

// readNodeMessage takes the message out of an error answer; FastAPI and OpenAI-style bodies both occur.
func readNodeMessage(body io.Reader) string {
	raw, err := io.ReadAll(io.LimitReader(body, maxNodeAnswerSize))
	if err != nil {
		return ""
	}
	var answer struct {
		Detail  any    `json:"detail"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &answer) != nil {
		return ""
	}
	for _, message := range []string{answer.Error.Message, answer.Message, detailText(answer.Detail)} {
		if message != "" {
			return shortMessage(message)
		}
	}
	return ""
}

func detailText(detail any) string {
	if detail == nil {
		return ""
	}
	if text, isText := detail.(string); isText {
		return text
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func shortMessage(message string) string {
	if characters := []rune(message); len(characters) > maxMessageLength {
		return string(characters[:maxMessageLength])
	}
	return message
}
