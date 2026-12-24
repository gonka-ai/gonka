package user

// SetUsageChallengeInvalidatedHandler runs the notification under the session lock, so it must not reenter the session.
func (s *Session) SetUsageChallengeInvalidatedHandler(handler func(escrowID string, nonce uint64)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usageChallengeInvalidated = handler
}
