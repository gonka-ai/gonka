package api

import "devshard/cmd/gateway/escrow"

func (s *Server) recordLimiterRefusal(model, label string) {
	if s.rejections != nil {
		s.rejections.Rejected(model, label)
	}
	if s.limiterBook != nil {
		s.limiterBook.RecordLimiterRejection(escrow.EffectiveEpoch(s.snapshots.Snapshot()), model, label)
	}
}
