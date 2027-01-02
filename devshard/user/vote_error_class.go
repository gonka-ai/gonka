package user

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"devshard/transport"
)

// See devshard/docs/user-timeouts.md, "Failure classes".
const (
	VoteErrorVersionUnsupported = "verifier_version_unsupported"
	VoteErrorEscrowMissing      = "verifier_escrow_missing"
	VoteErrorInferenceMissing   = "verifier_inference_missing"
	VoteErrorUnreachable        = "verifier_unreachable"
	VoteErrorQueueExpired       = "verifier_queue_expired"
	VoteErrorRPCTimeout         = "verifier_rpc_timeout"
)

var errVerifierQueueExpired = errors.New("verifier queue wait expired")

var errVoteNotSent = errors.New("vote not sent")

// See devshard/docs/user-timeouts.md, "Failure classes".
func classifyVoteError(err error) string {
	switch {
	case errors.Is(err, errVerifierQueueExpired):
		return VoteErrorQueueExpired
	case errors.Is(err, errVoteNotSent):
		return VoteErrorUnreachable
	}
	var upstream *transport.UpstreamStatusError
	if errors.As(err, &upstream) {
		return classifyUpstreamStatus(upstream)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return VoteErrorRPCTimeout
	}
	return VoteErrorUnreachable
}

func classifyUpstreamStatus(upstream *transport.UpstreamStatusError) string {
	switch {
	case upstream.StatusCode == http.StatusNotFound && strings.Contains(upstream.Body, "version"),
		upstream.StatusCode == http.StatusConflict && strings.Contains(upstream.Body, "session version"):
		return VoteErrorVersionUnsupported
	case strings.Contains(upstream.Body, "escrow not found"):
		return VoteErrorEscrowMissing
	case strings.Contains(upstream.Body, "expected started"),
		strings.Contains(upstream.Body, "expected pending"),
		strings.Contains(upstream.Body, "inference"):
		return VoteErrorInferenceMissing
	}
	return VoteErrorUnreachable
}

func dominantVoteError(counts map[string]int) string {
	dominant, dominantCount := "", 0
	for class, count := range counts {
		if count > dominantCount || (count == dominantCount && class < dominant) {
			dominant, dominantCount = class, count
		}
	}
	return dominant
}
