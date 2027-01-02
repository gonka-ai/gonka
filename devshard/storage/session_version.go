package storage

import (
	"fmt"
	"strings"
)

func requireSessionVersion(version string) (string, error) {
	if strings.TrimSpace(version) == "" {
		return "", ErrSessionVersionRequired
	}
	return version, nil
}

func finalizeSessionMeta(meta *SessionMeta) error {
	if meta == nil {
		return ErrSessionVersionRequired
	}
	if strings.TrimSpace(meta.Version) == "" {
		return fmt.Errorf("%w: escrow %s", ErrSessionVersionRequired, meta.EscrowID)
	}
	return nil
}
