package api

import (
	"net/http"

	"devshard/cmd/gateway/affinity"
	"devshard/cmd/gateway/filters"
)

func affinityKey(r *http.Request, identity credentials, normalized filters.Result) affinity.Key {
	if !identity.apiKey && !identity.admin {
		return affinity.NoKey
	}
	bearer, _ := bearerKey(r.Header.Get("Authorization"))
	return affinity.KeyFor(bearer, normalized.Model, normalized.Affinity.PromptCacheKey, normalized.Affinity.LeadingMessages)
}

type conversation struct {
	lookup affinity.Key
	digest affinity.Key
	issued string
}

func (s *Server) conversation(r *http.Request, identity credentials, normalized filters.Result) conversation {
	lookup := affinityKey(r, identity, normalized)
	if lookup == affinity.NoKey || normalized.Affinity.PromptCacheKey != filters.NoPromptCacheKey {
		return conversation{lookup: lookup, digest: lookup, issued: affinity.NoSession}
	}
	issued := s.issuedSession(lookup)
	bearer, _ := bearerKey(r.Header.Get("Authorization"))
	return conversation{lookup: lookup, digest: affinity.KeyFor(bearer, normalized.Model, issued, nil), issued: issued}
}

func (s *Server) issuedSession(lookup affinity.Key) string {
	if s.issuedSessions != nil {
		if issued := s.issuedSessions.Session(lookup); issued != affinity.NoSession {
			return issued
		}
	}
	return affinity.NewSession()
}
