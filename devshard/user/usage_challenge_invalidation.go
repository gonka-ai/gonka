package user

// SetUsageChallengeInvalidatedHandler installs the notification for a committed
// CPU invalidation. The handler runs under the session lock and must not call
// back into the session.
func (s *Session) SetUsageChallengeInvalidatedHandler(handler func(escrowID string, nonce uint64)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usageChallengeInvalidated = handler
}
