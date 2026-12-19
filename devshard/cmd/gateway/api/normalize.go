package api

import (
	"errors"
	"time"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
)

var ErrNormalizationsFull = errors.New("the gateway is normalizing as many requests as it can")

func (s *Server) normalize(body []byte, configured *config.Config, identity credentials) (filters.Result, time.Duration, error) {
	if !s.startNormalizing(configured.Limits.MaxConcurrentNormalizations, identity.admin) {
		return filters.Result{}, 0, ErrNormalizationsFull
	}
	defer s.normalizing.Add(-1)
	started := s.now()
	options := filterOptions(configured, identity.admin, s.servedModelVocabulary, s.modelFilters.Profiles())
	options.Affinity = configured.Affinity.Enabled
	normalized, err := filters.NormalizeRequest(body, options)
	return normalized, s.now().Sub(started), err
}

func (s *Server) startNormalizing(limit int64, admin bool) bool {
	for {
		running := s.normalizing.Load()
		if limit > 0 && running >= limit && !admin {
			return false
		}
		if s.normalizing.CompareAndSwap(running, running+1) {
			return true
		}
	}
}
