package accounting

// MediaTotals counts the images, videos and audio clips of the requests a host answered for the client, and the videos it was asked to generate. See docs/accounting.md, "Media".
type MediaTotals struct {
	ImageRequests         uint64 `json:"image_requests"`
	Images                uint64 `json:"images"`
	ImagePixels           uint64 `json:"image_pixels"`
	ImageTokens           uint64 `json:"image_tokens"`
	VideoRequests         uint64 `json:"video_requests"`
	Videos                uint64 `json:"videos"`
	AudioRequests         uint64 `json:"audio_requests"`
	AudioClips            uint64 `json:"audio_clips"`
	GeneratedVideos       uint64 `json:"generated_videos"`
	GeneratedVideoSeconds uint64 `json:"generated_video_seconds"`
	FailedVideos          uint64 `json:"failed_videos"`
}

func (t *MediaTotals) add(other MediaTotals) {
	t.ImageRequests += other.ImageRequests
	t.Images += other.Images
	t.ImagePixels += other.ImagePixels
	t.ImageTokens += other.ImageTokens
	t.VideoRequests += other.VideoRequests
	t.Videos += other.Videos
	t.AudioRequests += other.AudioRequests
	t.AudioClips += other.AudioClips
	t.GeneratedVideos += other.GeneratedVideos
	t.GeneratedVideoSeconds += other.GeneratedVideoSeconds
	t.FailedVideos += other.FailedVideos
}

// ModelMedia is one model's media over an epoch's escrows.
type ModelMedia struct {
	Model string `json:"model"`
	MediaTotals
}

func modelMediaOf(model string, escrows []*escrowLedger) ModelMedia {
	entry := ModelMedia{Model: model}
	for _, escrow := range escrows {
		for _, media := range escrow.media {
			entry.add(media)
		}
	}
	return entry
}

func (e *escrowLedger) addMedia(nonce uint64, record *nonceRecord, media MediaTotals) {
	if record.mediaCounted || media == (MediaTotals{}) {
		return
	}
	record.mediaCounted = true
	slotID := e.slotOf(nonce)
	total := e.media[slotID]
	total.add(media)
	e.media[slotID] = total
}
