package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"
)

// See devshard/docs/transport.md, "Retries over HTTP".
const (
	nonInferenceRetryBudget  = 5 * time.Second
	nonInferenceRetryInitial = 50 * time.Millisecond
)

// See devshard/docs/transport.md, "Grading a failure".
func SkipCatalogQuarantine(path string, statusCode int, routerError string) bool {
	if isInferencePath(path) {
		return false
	}
	if statusCode != http.StatusServiceUnavailable {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(routerError), DevshardErrorUndeclaredVersion)
}

func IsEscrowLookupLimited(statusCode int, devshardError string) bool {
	return statusCode == http.StatusTooManyRequests &&
		strings.EqualFold(strings.TrimSpace(devshardError), DevshardErrorEscrowLookupLimited)
}

func IsStorageBusy(err error) bool {
	return isUnavailableWithCode(err, DevshardErrorStorageBusy)
}

// Deprecated: challenge/apply no longer emit or require this wire code.
func IsHeaderPending(err error) bool {
	return isUnavailableWithCode(err, DevshardErrorHeaderPending)
}

func isUnavailableWithCode(err error, code string) bool {
	var status *UpstreamStatusError
	if errors.As(err, &status) {
		return status.StatusCode == http.StatusServiceUnavailable &&
			strings.EqualFold(strings.TrimSpace(status.DevshardError), code)
	}
	var ce *connect.Error
	if errors.As(err, &ce) && ce.Code() == connect.CodeUnavailable {
		return strings.EqualFold(strings.TrimSpace(ce.Meta().Get(HeaderDevshardError)), code)
	}
	return false
}

func IsEscrowLookupLimitedError(err error) bool {
	return isEscrowLookupLimitedError(err)
}

func isEscrowLookupLimitedError(err error) bool {
	var status *UpstreamStatusError
	if errors.As(err, &status) {
		return IsEscrowLookupLimited(status.StatusCode, status.DevshardError)
	}
	var ce *connect.Error
	if errors.As(err, &ce) && ce.Code() == connect.CodeResourceExhausted {
		return IsEscrowLookupLimited(http.StatusTooManyRequests, ce.Meta().Get(HeaderDevshardError))
	}
	return false
}

func isInferencePath(path string) bool {
	return strings.Contains(path, "/chat/completions")
}

func isContextFinished(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func IsRetryableNonInference(err error) bool {
	if err == nil {
		return false
	}
	if isContextFinished(err) || isEscrowLookupLimitedError(err) {
		return false
	}
	var status *UpstreamStatusError
	if errors.As(err, &status) {
		return status.StatusCode == http.StatusTooManyRequests ||
			status.StatusCode == http.StatusServiceUnavailable
	}
	switch connect.CodeOf(err) {
	case connect.CodeResourceExhausted:
		return !isConnectMessageTooLarge(err)
	case connect.CodeUnavailable:
		return true
	}
	return IsTransientWriteError(err)
}

func isConnectMessageTooLarge(err error) bool {
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		return false
	}
	msg := err.Error()
	var ce *connect.Error
	if errors.As(err, &ce) {
		msg = ce.Message()
	}
	return strings.Contains(msg, "larger than configured max") ||
		strings.Contains(msg, "exceeds sendMaxBytes") ||
		strings.Contains(msg, "exceeds getURLMaxBytes") ||
		strings.Contains(msg, "http.MaxBytesReader") ||
		strings.Contains(msg, "bandwidth exhausted") ||
		strings.Contains(msg, "attach request too large")
}

func gossipBatchError(err error) error {
	var status *UpstreamStatusError
	if errors.As(err, &status) {
		switch status.StatusCode {
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
			return fmt.Errorf("%w: %w", types.ErrGossipBatchRejected, err)
		}
	}
	if connect.CodeOf(err) == connect.CodeInvalidArgument || isConnectMessageTooLarge(err) {
		return fmt.Errorf("%w: %w", types.ErrGossipBatchRejected, err)
	}
	return err
}

func IsHeightSyncSeedPath(path string) bool {
	return strings.Contains(path, "/height-sync")
}

func shouldObserveUpstreamStatus(path string, statusCode int, _, _, routerError string) bool {
	if IsHeightSyncSeedPath(path) {
		return false
	}
	if SkipCatalogQuarantine(path, statusCode, routerError) {
		return false
	}
	return statusCode > 0
}

func connectAdmissionPath(escrowID, procedure string) string {
	switch procedure {
	case rpcpbconnect.SessionServiceChatProcedure:
		return "/sessions/" + escrowID + "/chat/completions"
	case rpcpbconnect.SessionServiceGetDiffsProcedure:
		return "/sessions/" + escrowID + "/diffs"
	case rpcpbconnect.SessionServiceGetMempoolProcedure:
		return "/sessions/" + escrowID + "/mempool"
	case rpcpbconnect.SessionServiceGetStateProcedure:
		return "/sessions/" + escrowID + "/state"
	case rpcpbconnect.SessionServiceGetSignaturesProcedure:
		return "/sessions/" + escrowID + "/signatures"
	case rpcpbconnect.SessionServiceVerifyTimeoutProcedure:
		return "/sessions/" + escrowID + "/verify-timeout"
	case rpcpbconnect.SessionServiceVerifyErrorMissProcedure:
		return "/sessions/" + escrowID + "/verify-error-miss"
	case rpcpbconnect.SessionServiceChallengeReceiptProcedure:
		return "/sessions/" + escrowID + "/challenge-receipt"
	case rpcpbconnect.SessionServiceSeedHeightSyncProcedure:
		return "/sessions/" + escrowID + "/height-sync"
	case rpcpbconnect.SessionServiceRepairHeightSyncProcedure:
		return "/sessions/" + escrowID + "/heightsync/repair"
	case rpcpbconnect.GossipServiceNonceProcedure:
		return "/sessions/" + escrowID + "/gossip/nonce"
	case rpcpbconnect.GossipServiceTxsProcedure:
		return "/sessions/" + escrowID + "/gossip/txs"
	case rpcpbconnect.PayloadServiceGetPayloadProcedure:
		return "/sessions/" + escrowID + "/payloads"
	default:
		return procedure
	}
}

func connectResultStatus(err error) (status int, devshardCode string, ok bool) {
	status, devshardCode, _, ok = ConnectApplicationStatus(err)
	return status, devshardCode, ok
}

func ConnectApplicationStatus(err error) (status int, devshardCode, message string, ok bool) {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return 0, "", "", false
	}
	if ce.Code() == connect.CodeDeadlineExceeded || isChatTransportFault(err) {
		return 0, "", "", false
	}
	devshardCode = ce.Meta().Get(HeaderDevshardError)
	message = ce.Message()
	switch ce.Code() {
	case connect.CodeResourceExhausted:
		if isConnectMessageTooLarge(err) {
			return http.StatusRequestEntityTooLarge, devshardCode, message, true
		}
		return http.StatusTooManyRequests, devshardCode, message, true
	case connect.CodeUnavailable:
		return http.StatusServiceUnavailable, devshardCode, message, true
	case connect.CodePermissionDenied:
		return http.StatusForbidden, devshardCode, message, true
	case connect.CodeInvalidArgument:
		return http.StatusBadRequest, devshardCode, message, true
	case connect.CodeUnauthenticated:
		return http.StatusUnauthorized, devshardCode, message, true
	case connect.CodeNotFound:
		return http.StatusNotFound, devshardCode, message, true
	case connect.CodeUnimplemented:
		return http.StatusNotImplemented, devshardCode, message, true
	case connect.CodeAlreadyExists:
		return http.StatusConflict, devshardCode, message, true
	case connect.CodeFailedPrecondition:
		return http.StatusPreconditionFailed, devshardCode, message, true
	default:
		return http.StatusInternalServerError, devshardCode, message, true
	}
}

func isChatTransportFault(err error) bool {
	if err == nil || isContextDone(err) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return isRPCH2TransportMiss(err)
}

func ConnectRetryAfter(err error) time.Duration {
	return connectRetryAfter(err)
}

func connectRetryAfter(err error) time.Duration {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return 0
	}
	raw := strings.TrimSpace(ce.Meta().Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if n, convErr := strconv.Atoi(raw); convErr == nil {
		if n <= 0 {
			return 0
		}
		return time.Duration(min(int64(n), math.MaxInt64/int64(time.Second))) * time.Second
	}
	when, parseErr := http.ParseTime(raw)
	if parseErr != nil {
		return 0
	}
	d := time.Until(when)
	if d < 0 {
		return 0
	}
	return d
}

func isQuotaResourceExhausted(err error) bool {
	return connect.CodeOf(err) == connect.CodeResourceExhausted && !isConnectMessageTooLarge(err)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func nonInferenceRetryDeadline(ctx context.Context) time.Time {
	deadline := time.Now().Add(nonInferenceRetryBudget)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		return dl
	}
	return deadline
}
