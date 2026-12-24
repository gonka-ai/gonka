package video

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	jobSuffix     = ".json"
	fileSuffix    = ".mp4"
	partialSuffix = ".part"

	directoryMode = 0o700

	doneProgress = 100
	// videoRetention is how long a video is kept after the last change of its job, above the two hours a check may need.
	videoRetention = 24 * time.Hour
	// unfinishedRetention is longer: a host that was down must still know it ordered a video, or it may order it again.
	unfinishedRetention = 7 * videoRetention
)

// Why a video cannot be read or deleted: the host keeps nothing about it, it is still being generated, or it has no finished file.
var (
	ErrNotFound     = errors.New("video not found")
	ErrStillRunning = errors.New("the video is still being generated")
	ErrNotReady     = errors.New("the video has no finished file")
)

// Status is where a video stands, as the ML node names it.
type Status string

const (
	StatusQueued     Status = "queued"
	StatusInProgress Status = "in_progress"
	StatusCompleted  Status = "completed"
	StatusFailed     Status = "failed"
)

// State is what the escrow owner sees of a video.
type State struct {
	Status   Status   `json:"status"`
	Progress int      `json:"progress"`
	Bytes    int64    `json:"bytes,omitempty"`
	SHA256   string   `json:"sha256,omitempty"`
	Error    *Failure `json:"error,omitempty"`
}

type videoKey struct {
	escrowID string
	nonce    uint64
}

func (k videoKey) name() string {
	return k.escrowID + "-" + strconv.FormatUint(k.nonce, 10)
}

// job is a video as kept on disk: what its owner is told, and enough to resume it after a restart. Prompt is bytes, so that it is read back as it was signed. MadeAt stays zero when the process that ordered the video did not see it made.
type job struct {
	Endpoint  string          `json:"endpoint,omitempty"`
	VideoID   string          `json:"video_id,omitempty"`
	Prompt    []byte          `json:"prompt,omitempty"`
	Committed *committed      `json:"committed,omitempty"`
	MadeAt    time.Time       `json:"made_at"`
	State     State           `json:"state"`
	Response  json.RawMessage `json:"response,omitempty"`
	Tokens    uint64          `json:"tokens,omitempty"`
}

func (j job) isFinished() bool { return len(j.Response) > 0 }

// Library keeps videos on disk.
type Library struct {
	directory string
}

// NewLibrary opens the directory videos are kept in.
func NewLibrary(directory string) (*Library, error) {
	if err := os.MkdirAll(directory, directoryMode); err != nil {
		return nil, fmt.Errorf("create the video directory: %w", err)
	}
	return &Library{directory: directory}, nil
}

// State reports a video of an escrow's nonce.
func (l *Library) State(escrowID string, nonce uint64) (State, error) {
	stored, err := l.load(videoKey{escrowID, nonce})
	if err != nil {
		return State{}, err
	}
	return stored.State, nil
}

// Open returns the finished file. The caller closes it.
func (l *Library) Open(escrowID string, nonce uint64) (*os.File, error) {
	file, err := os.Open(l.path(videoKey{escrowID, nonce}, fileSuffix))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotReady
	}
	if err != nil {
		return nil, fmt.Errorf("open the video: %w", err)
	}
	return file, nil
}

// Delete removes a video that is no longer running.
func (l *Library) Delete(escrowID string, nonce uint64) error {
	key := videoKey{escrowID, nonce}
	stored, err := l.load(key)
	if err != nil {
		return err
	}
	if !stored.isFinished() {
		return ErrStillRunning
	}
	return errors.Join(removeIfPresent(l.path(key, fileSuffix)), removeIfPresent(l.path(key, jobSuffix)))
}

// RemoveExpired deletes everything older than videoRetention, and an unfinished job once it is older than unfinishedRetention.
func (l *Library) RemoveExpired(now time.Time) error {
	entries, err := os.ReadDir(l.directory)
	if err != nil {
		return fmt.Errorf("list videos: %w", err)
	}
	var failures []error
	for _, entry := range entries {
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if age := now.Sub(info.ModTime()); age > videoRetention && (age > unfinishedRetention || !l.isUnfinishedJob(entry.Name())) {
			failures = append(failures, removeIfPresent(filepath.Join(l.directory, entry.Name())))
		}
	}
	return errors.Join(failures...)
}

func (l *Library) isUnfinishedJob(name string) bool {
	if !strings.HasSuffix(name, jobSuffix) {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(l.directory, name))
	var stored job
	return err == nil && json.Unmarshal(raw, &stored) == nil && !stored.isFinished()
}

// Prompts returns the signed prompt of every video of the escrow that is kept here, by nonce.
func (r *Runner) Prompts(escrowID string) (map[uint64][]byte, error) {
	entries, err := os.ReadDir(r.library.directory)
	if err != nil {
		return nil, fmt.Errorf("list videos: %w", err)
	}
	prompts := make(map[uint64][]byte)
	var failures []error
	for _, entry := range entries {
		name, isOfEscrow := strings.CutPrefix(entry.Name(), escrowID+"-")
		digits, isJob := strings.CutSuffix(name, jobSuffix)
		nonce, err := strconv.ParseUint(digits, 10, 64)
		if !isOfEscrow || !isJob || err != nil {
			continue
		}
		stored, err := r.library.load(videoKey{escrowID, nonce})
		if err != nil {
			failures = append(failures, err)
		} else if len(stored.Prompt) > 0 {
			prompts[nonce] = stored.Prompt
		}
	}
	return prompts, errors.Join(failures...)
}

func (l *Library) load(key videoKey) (job, error) {
	raw, err := os.ReadFile(l.path(key, jobSuffix))
	if errors.Is(err, fs.ErrNotExist) {
		return job{}, ErrNotFound
	}
	if err != nil {
		return job{}, fmt.Errorf("read the video job: %w", err)
	}
	var stored job
	if err := json.Unmarshal(raw, &stored); err != nil {
		return job{}, fmt.Errorf("read the video job: %w", err)
	}
	return stored, nil
}

func (l *Library) save(key videoKey, stored job) error {
	raw, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("encode the video job: %w", err)
	}
	_, err = l.replace(l.path(key, jobSuffix), func(file io.Writer) (int64, error) {
		written, err := file.Write(raw)
		return int64(written), err
	})
	return err
}

// replace writes a whole file beside the target first, so a crash never leaves half of one.
func (l *Library) replace(path string, write func(io.Writer) (int64, error)) (int64, error) {
	file, err := os.CreateTemp(l.directory, filepath.Base(path)+".*"+partialSuffix)
	if err != nil {
		return 0, fmt.Errorf("create a video file: %w", err)
	}
	size, err := write(file)
	now := time.Now()
	if err = errors.Join(err, file.Close(), os.Chtimes(file.Name(), now, now)); err == nil {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		return 0, errors.Join(fmt.Errorf("keep a video file: %w", err), removeIfPresent(file.Name()))
	}
	return size, nil
}

func (l *Library) path(key videoKey, suffix string) string {
	return filepath.Join(l.directory, key.name()+suffix)
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove a video file: %w", err)
	}
	return nil
}
