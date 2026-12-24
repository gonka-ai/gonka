package session

import (
	"fmt"

	"devshard/cmd/devshardd/video"
)

// SetVideos makes Register serve the library's videos to their escrow owners.
func (m *HostManager) SetVideos(videos *video.Library) {
	m.videos = videos
}

// EscrowOwner returns the creator of an escrow this host has or had a session for.
func (m *HostManager) EscrowOwner(escrowID string) (string, error) {
	meta, err := m.store.GetSessionMeta(escrowID)
	if err != nil {
		return "", fmt.Errorf("get session meta: %w", err)
	}
	return meta.CreatorAddr, nil
}
