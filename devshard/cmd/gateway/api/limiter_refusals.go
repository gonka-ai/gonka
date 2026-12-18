package api

import (
	"devshard/cmd/gateway/escrow"
	"devshard/cmd/gateway/journal"
)

func (s *Server) bookLimiterRefusal(err error, line journal.RequestLine) {
	label, refused := limiterRefusal(err)
	if !refused || s.rejections == nil {
		return
	}
	s.rejections.Rejected(line.Model, label)
	if s.limiterBook != nil {
		s.limiterBook.RecordLimiterRejection(escrow.EffectiveEpoch(s.snapshots.Snapshot()), line.Model, label)
	}
	line.LimiterReason = label
	s.events.RequestThrottled(line)
}
