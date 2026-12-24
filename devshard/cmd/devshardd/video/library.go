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
	"sync"
	"time"
)

const (
	jobSuffix     = ".json"
	fileSuffix    = ".mp4"
	partialSuffix = ".part"

	directoryMode = 0o700

	doneProgress   = 100
	watcherTimeout = 2 * time.Minute
	touchInterval  = watcherTimeout / 4
)

// Why a video cannot be read or deleted: the host keeps nothing about it, it is still being generated, or it has no finished file.
var (
	ErrNotFound     = errors.New("video not found")
	ErrStillRunning = errors.New("the video is still being generated")
	ErrNotReady     = errors.New("the video has no finished file")
)

// Status is where a video stands. All but StatusInterrupted are the ML node's own words. An interrupted video lost its watcher to a restart, and sending its nonce again resumes it.
type Status string

const (
	StatusQueued      Status = "queued"
	StatusInProgress  Status = "in_progress"
	StatusCompleted   Status = "completed"
	StatusFailed      Status = "failed"
	StatusInterrupted Status = "interrupted"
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

// job is a video as kept on disk: what its owner is told, and enough to resume it after a restart. The process that generates it keeps the file's modification time fresh, so another process of the host can tell a live job from an abandoned one.
type job struct {
	Endpoint string          `json:"endpoint,omitempty"`
	VideoID  string          `json:"video_id,omitempty"`
	Deadline time.Time       `json:"deadline"`
	State    State           `json:"state"`
	Response json.RawMessage `json:"response,omitempty"`
	Tokens   uint64          `json:"tokens,omitempty"`

	touchedAt time.Time
}

func (j job) isFinished() bool { return len(j.Response) > 0 }

func (j job) isAbandoned(now time.Time) bool {
	return !j.isFinished() && now.Sub(j.touchedAt) > watcherTimeout
}

// Library keeps videos on disk and counts the ones this process is generating.
type Library struct {
	directory  string
	retention  time.Duration
	maxRunning int

	mu      sync.Mutex
	running int
}

// NewLibrary opens the directory videos are kept in. maxRunning is how many this host generates at once.
func NewLibrary(directory string, maxRunning int, retention time.Duration) (*Library, error) {
	if err := os.MkdirAll(directory, directoryMode); err != nil {
		return nil, fmt.Errorf("create the video directory: %w", err)
	}
	return &Library{directory: directory, retention: retention, maxRunning: maxRunning}, nil
}

// State reports a video of an escrow's nonce.
func (l *Library) State(escrowID string, nonce uint64) (State, error) {
	stored, err := l.load(videoKey{escrowID, nonce})
	if err != nil {
		return State{}, err
	}
	if stored.isAbandoned(time.Now()) {
		return State{Status: StatusInterrupted}, nil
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

// removeExpired deletes everything older than the retention. It returns the interrupted jobs among it that name a video on an ML node.
func (l *Library) removeExpired(now time.Time) (interrupted []job, err error) {
	entries, err := os.ReadDir(l.directory)
	if err != nil {
		return nil, fmt.Errorf("list videos: %w", err)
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
		if now.Sub(info.ModTime()) <= l.retention {
			continue
		}
		path := filepath.Join(l.directory, entry.Name())
		if filepath.Ext(path) == jobSuffix {
			// A job that cannot be read names no video, and goes like the rest.
			if expired, err := readJob(path); err == nil && !expired.isFinished() && expired.VideoID != "" {
				interrupted = append(interrupted, expired)
			}
		}
		failures = append(failures, removeIfPresent(path))
	}
	return interrupted, errors.Join(failures...)
}

// claim takes one of the host's places. A video that already runs on the ML node never waits for one.
func (l *Library) claim(isOnNode bool) (release func(), isClaimed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !isOnNode && l.running >= l.maxRunning {
		return nil, false
	}
	l.running++
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.running--
	}, true
}

func (l *Library) load(key videoKey) (job, error) {
	return readJob(l.path(key, jobSuffix))
}

func readJob(path string) (job, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return job{}, ErrNotFound
	}
	if err != nil {
		return job{}, fmt.Errorf("read the video job: %w", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return job{}, fmt.Errorf("read the video job: %w", err)
	}
	var stored job
	if err := json.Unmarshal(raw, &stored); err != nil {
		return job{}, fmt.Errorf("read the video job: %w", err)
	}
	stored.touchedAt = info.ModTime()
	return stored, nil
}

// touch keeps a job from looking abandoned.
func (l *Library) touch(key videoKey) error {
	now := time.Now()
	if err := os.Chtimes(l.path(key, jobSuffix), now, now); err != nil {
		return fmt.Errorf("touch the video job: %w", err)
	}
	return nil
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
