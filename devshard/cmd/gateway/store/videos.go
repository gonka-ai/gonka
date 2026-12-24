package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// VideoRecord is one video a client asked for and where it is made, without its prompt. See README.md, "Generated videos".
type VideoRecord struct {
	ID            string
	Caller        string
	RequestHash   string
	Model         string
	EscrowID      string
	Nonce         uint64
	PrivateKeyEnv string
	Participant   string
	HostURL       string
	Width         uint64
	Height        uint64
	Seconds       uint64
	FPS           uint64
	Tokens        uint64
	Status        VideoStatus
	Progress      int
	Failure       VideoFailure
	CreatedAt     time.Time
	Deadline      time.Time
}

const videoColumns = `id, caller, request_hash, model, escrow_id, nonce, private_key_env, participant, host_url,
	width, height, seconds, fps, tokens, status, progress, failure, created_at, deadline`

// SaveVideo writes a video's row; a second save replaces what changes while the video is made.
func (s *Store) SaveVideo(ctx context.Context, video VideoRecord) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO generated_videos (`+videoColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET status = excluded.status, progress = excluded.progress, failure = excluded.failure`,
		video.ID, video.Caller, video.RequestHash, video.Model, video.EscrowID, video.Nonce, video.PrivateKeyEnv, video.Participant, video.HostURL,
		video.Width, video.Height, video.Seconds, video.FPS, video.Tokens, video.Status, video.Progress, video.Failure,
		FormatTime(video.CreatedAt), FormatTime(video.Deadline))
	if err != nil {
		return fmt.Errorf("saving video %s: %w", video.ID, err)
	}
	return nil
}

// Video reads one video's row.
func (s *Store) Video(ctx context.Context, id string) (VideoRecord, bool, error) {
	video, err := scanVideo(s.db.QueryRowContext(ctx, `SELECT `+videoColumns+` FROM generated_videos WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return VideoRecord{}, false, nil
	}
	if err != nil {
		return VideoRecord{}, false, fmt.Errorf("reading video %s: %w", id, err)
	}
	return video, true, nil
}

// UnfinishedVideos lists the videos still being made, oldest first.
func (s *Store) UnfinishedVideos(ctx context.Context) ([]VideoRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+videoColumns+` FROM generated_videos
		WHERE status IN (?, ?) ORDER BY created_at`, VideoQueued, VideoInProgress)
	if err != nil {
		return nil, fmt.Errorf("listing videos: %w", err)
	}
	defer rows.Close()
	var videos []VideoRecord
	for rows.Next() {
		video, err := scanVideo(rows)
		if err != nil {
			return nil, fmt.Errorf("listing videos: %w", err)
		}
		videos = append(videos, video)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing videos: %w", err)
	}
	return videos, nil
}

func (s *Store) DeleteVideo(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM generated_videos WHERE id = ?`, id); err != nil {
		return fmt.Errorf("deleting video %s: %w", id, err)
	}
	return nil
}

// DeleteVideosBefore forgets every video whose deadline passed before the moment.
func (s *Store) DeleteVideosBefore(ctx context.Context, moment time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM generated_videos WHERE deadline < ?`, FormatTime(moment)); err != nil {
		return fmt.Errorf("deleting old videos: %w", err)
	}
	return nil
}

func scanVideo(row interface {
	Scan(destinations ...any) error
}) (VideoRecord, error) {
	var video VideoRecord
	var createdAt, deadline string
	err := row.Scan(&video.ID, &video.Caller, &video.RequestHash, &video.Model, &video.EscrowID, &video.Nonce, &video.PrivateKeyEnv, &video.Participant, &video.HostURL,
		&video.Width, &video.Height, &video.Seconds, &video.FPS, &video.Tokens, &video.Status, &video.Progress, &video.Failure,
		&createdAt, &deadline)
	if err != nil {
		return VideoRecord{}, err
	}
	if video.CreatedAt, err = parseTime(createdAt); err != nil {
		return VideoRecord{}, fmt.Errorf("parsing created_at %q: %w", createdAt, err)
	}
	if video.Deadline, err = parseTime(deadline); err != nil {
		return VideoRecord{}, fmt.Errorf("parsing deadline %q: %w", deadline, err)
	}
	return video, nil
}
