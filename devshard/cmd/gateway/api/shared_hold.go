package api

import (
	"errors"
	"sync/atomic"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
)

const callersFillingTheMediaBudget = 2

type sharedHold struct {
	holders atomic.Int32
	release func()
}

func newSharedHold(release func()) *sharedHold {
	hold := &sharedHold{release: release}
	hold.holders.Store(1)
	return hold
}

func (h *sharedHold) share() func() {
	h.holders.Add(1)
	return h.done
}

func (h *sharedHold) done() {
	if h.holders.Add(-1) == 0 {
		h.release()
	}
}

func (s *Server) holdMediaBody(normalized filters.Result, identity credentials) (*sharedHold, error) {
	if normalized.Media.IsEmpty() {
		return newSharedHold(func() {}), nil
	}
	bodyBytes := int64(len(normalized.Body))
	share := s.mediaBodies.forCaller(identity.caller(), mediaShareLimit(s.config.Load(), identity))
	err := share.reserve(bodyBytes)
	if errors.Is(err, ErrCallerBodyShareFull) {
		return nil, ErrCallerMediaShareFull
	}
	if err != nil {
		return nil, ErrMediaBodiesFull
	}
	return newSharedHold(func() { share.release(bodyBytes) }), nil
}

func mediaShareLimit(configured *config.Config, identity credentials) int64 {
	whole := configured.Limits.MaxMediaRequestBytes
	if identity.admin {
		return whole
	}
	return max(whole/callersFillingTheMediaBudget, filters.MaxBodyBytes)
}

func finishBoth(first, second func()) func() {
	return func() {
		first()
		second()
	}
}
