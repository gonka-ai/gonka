package api

import (
	"errors"
	"time"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
)

var ErrNormalizationsFull = errors.New("the gateway is normalizing as many requests as it can")

func (s *Server) normalize(body []byte, configured *config.Config, identity credentials) (filters.Result, time.Duration, error) {
	running := s.normalizing.Add(1)
	defer s.normalizing.Add(-1)
	if limit := configured.Limits.MaxConcurrentNormalizations; limit > 0 && running > limit && !identity.admin {
		return filters.Result{}, 0, ErrNormalizationsFull
	}
	started := s.now()
	normalized, err := filters.NormalizeRequest(body, filterOptions(configured, identity.admin, s.servedModelVocabulary, s.modelFilters.Profiles()))
	return normalized, s.now().Sub(started), err
}
