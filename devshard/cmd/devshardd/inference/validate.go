package inference

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"common/completionapi"
	"common/httpguard"
	commonvalidation "common/validation"

	"connectrpc.com/connect"
	"github.com/productscience/inference/x/inference/calculations"
	chaintypes "github.com/productscience/inference/x/inference/types"

	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/observability"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/types"
)

// errExecutorPayloadFault tags failures that are the executor's responsibility
// (payload HTTP errors, bad signature, hash mismatch). Validator.Validate
// converts tagged errors into Valid:false when the vote-false-on-fetch switch
// is on.
var errExecutorPayloadFault = errors.New("executor payload fault")

func tagExecutorPayloadFault(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errExecutorPayloadFault) {
		return err
	}
	return fmt.Errorf("%w: %w", errExecutorPayloadFault, err)
}

type payloadVerificationError struct {
	error
	fault types.UsageChallengeFault
}

func (e payloadVerificationError) Unwrap() error { return e.error }

func signPayloadRequest(
	recorder PayloadAuthClient,
	inferenceID string,
	timestamp int64,
	validatorAddress string,
	epochID uint64,
) (string, error) {
	components := calculations.SignatureComponents{
		Payload:         inferenceID,
		EpochId:         epochID,
		Timestamp:       timestamp,
		TransferAddress: validatorAddress,
		ExecutorAddress: "",
	}

	return calculations.Sign(recorder, components, calculations.Developer)
}

func resolveExecutorPubKeys(ctx context.Context, recorder PayloadAuthClient, executorAddress string) ([]string, error) {
	qc := recorder.NewInferenceQueryClient()

	grantees, err := qc.GranteesByMessageType(ctx, &chaintypes.QueryGranteesByMessageTypeRequest{
		GranterAddress: executorAddress,
		MessageTypeUrl: "/inference.inference.MsgStartInference",
	})
	if err != nil {
		return nil, fmt.Errorf("query executor grantees: %w", err)
	}
	pubkeys := make([]string, 0, len(grantees.Grantees)+1)
	for _, g := range grantees.Grantees {
		pubkeys = append(pubkeys, g.PubKey)
	}

	participant, err := qc.AccountByAddress(ctx, &chaintypes.QueryAccountByAddressRequest{
		Address: executorAddress,
	})
	if err != nil {
		return nil, fmt.Errorf("query executor participant: %w", err)
	}
	if participant.Pubkey != "" {
		pubkeys = append(pubkeys, participant.Pubkey)
	}
	return pubkeys, nil
}

func fetchPayloadsFromExecutor(
	ctx context.Context,
	br bridge.MainnetBridge,
	recorder PayloadAuthClient,
	req devshardpkg.ValidateRequest,
	inferenceID string,
	epochID uint64,
	requestPath string,
	client *http.Client,
	rpcFor func(executorURL, executorAddr, escrowID string) *transport.RPCClient,
) ([]byte, []byte, error) {
	executorInfo, err := br.GetHostInfo(req.ExecutorAddress)
	if err != nil {
		err = fmt.Errorf("get executor info: %w", err)
		// Only the executor can set its own InferenceUrl, so a record too large to read is its fault.
		if queryOutOfGas(err) {
			return nil, nil, tagExecutorPayloadFault(err)
		}
		return nil, nil, err
	}
	// A blank InferenceUrl is the executor's own on-chain record. Whitespace
	// used to pass this check, then fail later as a local configuration miss
	// and draw no vote.
	if strings.TrimSpace(executorInfo.URL) == "" {
		return nil, nil, tagExecutorPayloadFault(fmt.Errorf("executor has no URL"))
	}

	validatorAddress := recorder.GetAccountAddress()
	var rpc *transport.RPCClient
	if rpcFor != nil {
		rpc = rpcFor(executorInfo.URL, req.ExecutorAddress, req.EscrowID)
	}
	// Each attempt signs a fresh timestamp: the executor refuses one older
	// than 60s, and the rate-limit retry waits 30s or more.
	var signErr error
	payloadResp, err := fetchPayloadsWithRateLimitRetry(ctx, req, func(ctx context.Context) (*commonvalidation.PayloadResponse, error) {
		return fetchPastRefusedDoor(ctx, br, rpc, req.EscrowID, func(ctx context.Context) (*commonvalidation.PayloadResponse, error) {
			timestamp := time.Now().UnixNano()
			signature, err := signPayloadRequest(recorder, inferenceID, timestamp, validatorAddress, epochID)
			if err != nil {
				signErr = fmt.Errorf("sign request: %w", err)
				return nil, signErr
			}
			return fetchSignedPayloads(
				ctx, client, rpc, executorInfo.URL, requestPath,
				inferenceID, validatorAddress, timestamp, epochID, signature,
				commonvalidation.PayloadResponseByteLimit(req.OutputTokens),
			)
		})
	})
	if signErr != nil {
		return nil, nil, signErr
	}
	if err != nil {
		return nil, nil, classifyPayloadFetchError(ctx, err)
	}

	encodedPubKeys, err := resolveExecutorPubKeys(ctx, recorder, req.ExecutorAddress)
	if err != nil {
		err = fmt.Errorf("resolve executor pubkeys: %w", err)
		// Only the executor can add grants from its address, so a scan of them that runs out of query gas is its fault.
		if queryOutOfGas(err) {
			return nil, nil, tagExecutorPayloadFault(err)
		}
		return nil, nil, err
	}

	if err := commonvalidation.VerifyExecutorPayloadSignature(
		inferenceID,
		payloadResp.PromptPayload,
		payloadResp.ResponsePayload,
		payloadResp.ExecutorSignature,
		req.ExecutorAddress,
		encodedPubKeys,
	); err != nil {
		return nil, nil, tagExecutorPayloadFault(payloadVerificationError{
			error: fmt.Errorf("verify executor signature: %w", err),
			fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH,
		})
	}

	if err := verifyFetchedPayloadHashes(req, payloadResp.PromptPayload, payloadResp.ResponsePayload); err != nil {
		return nil, nil, err
	}
	return payloadResp.PromptPayload, payloadResp.ResponsePayload, nil
}

func verifyFetchedPayloadHashes(req devshardpkg.ValidateRequest, promptPayload, responsePayload []byte) error {
	promptHash := sha256.Sum256(promptPayload)
	if !bytes.Equal(promptHash[:], req.PromptHash) {
		return tagExecutorPayloadFault(fmt.Errorf("%w: prompt expected %x got %x", commonvalidation.ErrHashMismatch, req.PromptHash, promptHash[:]))
	}

	responseHash := sha256.Sum256(responsePayload)
	if !bytes.Equal(responseHash[:], req.ResponseHash) {
		return tagExecutorPayloadFault(fmt.Errorf("%w: response expected %x got %x", commonvalidation.ErrHashMismatch, req.ResponseHash, responseHash[:]))
	}

	served, err := completionapi.StripForGateway(responsePayload)
	if err != nil {
		return tagExecutorPayloadFault(payloadVerificationError{
			error: fmt.Errorf("%w: served view: %w", commonvalidation.ErrHashMismatch, err),
			fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD,
		})
	}
	servedHash := sha256.Sum256(served)
	if !bytes.Equal(servedHash[:], req.ServedHash) {
		return tagExecutorPayloadFault(fmt.Errorf("%w: served expected %x got %x", commonvalidation.ErrHashMismatch, req.ServedHash, servedHash[:]))
	}
	return nil
}

const payloadFetchAttempts = 2

// payloadFetchTimeout bounds the whole GET including body transfer. A streamed
// or large payload can still complete after headers; shrinking this to the
// TTFB budget would clip honest work.
const payloadFetchTimeout = 30 * time.Second

// payloadFetchHeaderTimeout is time-to-first-byte: dial, TLS, and response
// headers. A silent executor fails here instead of occupying a worker for the
// full body timeout on each attempt. Overridable in tests.
var payloadFetchHeaderTimeout = 10 * time.Second

var payloadFetchRetryBackoff = 500 * time.Millisecond

// payloadRateLimitRetryDelay is the wait before the one retry after a 429.
// A longer Retry-After from the executor wins, up to
// payloadRateLimitRetryMaxDelay. escrow_lookup_limited carries no
// Retry-After and counts lookups over a sliding minute, so it waits
// payloadEscrowLookupRetryDelay. All are overridable in tests.
var (
	payloadRateLimitRetryDelay    = 30 * time.Second
	payloadEscrowLookupRetryDelay = time.Minute
	payloadRateLimitRetryMaxDelay = time.Minute
)

func newPayloadFetchClient() *http.Client {
	transport := cloneHTTPTransport()
	transport.ResponseHeaderTimeout = payloadFetchHeaderTimeout
	transport.TLSHandshakeTimeout = payloadFetchHeaderTimeout
	// The URL is the executor's on-chain InferenceUrl, which the executor
	// controls: carry the dial-time SSRF guard like the dapi payload client
	// (common/validation.PayloadRetrievalClient). See common/httpguard.
	transport.DialContext = (&net.Dialer{
		Timeout:   payloadFetchHeaderTimeout,
		KeepAlive: 30 * time.Second,
		Control:   httpguard.DialControl,
	}).DialContext

	// net/http ignores ResponseHeaderTimeout on HTTP/2, which would silently
	// give a TLS executor the full body timeout to send headers. A payload GET
	// is one small JSON document, so pin HTTP/1.1 to keep the TTFB bound.
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}

	return &http.Client{
		Timeout:   payloadFetchTimeout,
		Transport: ttfbRoundTripper{base: transport},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func cloneHTTPTransport() *http.Transport {
	if t, ok := http.DefaultTransport.(*http.Transport); ok && t != nil {
		return t.Clone()
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// ttfbRoundTripper records time-to-first-byte for a payload GET. RoundTrip
// returns once the response headers are parsed and before the body is read, so
// its duration is exactly TTFB.
//
// Only successful round trips are recorded. A blackholing executor would
// otherwise fill the histogram with samples pinned at the header timeout,
// inflating the very p99 the timeout is meant to be sized from.
type ttfbRoundTripper struct {
	base http.RoundTripper
}

func (t ttfbRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	observability.ObservePayloadFetchTTFB(time.Since(start))
	return resp, nil
}

// errPayloadRPCUnavailable is a local configuration miss. It is not an
// executor fault: the retired HTTP payload route answers 410, and voting
// Valid:false on that would punish an honest executor.
var errPayloadRPCUnavailable = errors.New("payload is served over Connect; the HTTP payload route is retired")

// ErrPayloadRateLimited is a 429 from the executor, including
// escrow_lookup_limited. It describes the caller's rate, not the payload,
// so fetchPayloadsWithRateLimitRetry waits and fetches once more before a
// 429 can become a verdict.
var ErrPayloadRateLimited = errors.New("payload fetch rate limited")

// errPayloadRateLimitRetried marks a 429 on the retry after the wait.
// classifyPayloadFetchError tags only this one as an executor fault.
var errPayloadRateLimitRetried = errors.New("still rate limited after retry")

type payloadFetchInterruptedError struct {
	error
	priorRefusal error
}

// Keep the prior refusal out of the error chain used by ML validation.
func (e payloadFetchInterruptedError) Unwrap() error { return e.error }

func withPriorPayloadRefusal(ctx context.Context, err, refusal error) error {
	if err != nil && ctx.Err() != nil && !transport.OutboundPeersReleased() &&
		(refusal != nil || errors.Is(classifyPayloadFetchError(context.WithoutCancel(ctx), err), errExecutorPayloadFault)) {
		return payloadFetchInterruptedError{error: err, priorRefusal: refusal}
	}
	return err
}

// classifyPayloadFetchError leaves a failure of this process's closed peer
// untagged, so the lease is released and another generation can fetch. A
// payload that is gone, too large, or never reached because the executor
// did not finish Attach is the executor's result. A 429 is the executor's
// result only after the retry. A bare ErrPeerNotReady is still this
// process's own session; ErrPeerPayloadUnanswered is the executor's missing
// session.
func classifyPayloadFetchError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, commonvalidation.ErrPayloadGone) || errors.Is(err, errPayloadRPCUnavailable) || ctx.Err() != nil {
		return err
	}
	if errors.Is(err, ErrPayloadRateLimited) {
		if errors.Is(err, errPayloadRateLimitRetried) && !transport.OutboundPeersReleased() {
			return tagExecutorPayloadFault(err)
		}
		return err
	}
	if errors.Is(err, commonvalidation.ErrPayloadTooLarge) {
		return tagExecutorPayloadFault(err)
	}
	if errors.Is(err, transport.ErrPeerPayloadUnanswered) && !transport.OutboundPeersReleased() {
		return tagExecutorPayloadFault(err)
	}
	if errors.Is(err, transport.ErrPeerNotReady) || transport.OutboundPeersReleased() {
		return err
	}
	return tagExecutorPayloadFault(err)
}

var (
	// doorRefusalCheckTimeout bounds the chain query behind fetchPastRefusedDoor.
	doorRefusalCheckTimeout = 5 * time.Second
	// doorRefusalRetryGap paces re-Attach on a refused door.
	doorRefusalRetryGap = 250 * time.Millisecond
)

// fetchPastRefusedDoor retries fetch while the executor keeps closing the
// Attach door ("escrow settled / not found") on an escrow this host's chain
// says is open. A refusal that lasts the whole header budget is the
// executor's fault, like an executor that never answers Attach. A refusal
// seen once keeps this attempt retrying even if a concurrent fetch revives
// the shared door.
func fetchPastRefusedDoor(ctx context.Context, br bridge.MainnetBridge, rpc *transport.RPCClient, escrowID string, fetch func(context.Context) (*commonvalidation.PayloadResponse, error)) (*commonvalidation.PayloadResponse, error) {
	deadline := time.Now().Add(payloadFetchHeaderTimeout)
	seen, refused := rpc.DoorRefusals(), rpc.DoorRefused()
	checked, open := false, false
	for {
		resp, err := fetch(ctx)
		if err == nil || ctx.Err() != nil || errors.Is(err, errExecutorPayloadFault) ||
			!errors.Is(err, transport.ErrPeerNotReady) || transport.OutboundPeersReleased() {
			return resp, err
		}
		refused = refused || rpc.DoorRefused() || rpc.DoorRefusals() != seen
		if !refused {
			return resp, err
		}
		if !checked {
			checked, open = true, escrowOpen(br, escrowID)
		}
		if !open {
			return resp, err
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			// Ask again: this host's node may have lagged the settle.
			if !escrowOpen(br, escrowID) {
				return resp, err
			}
			return nil, tagExecutorPayloadFault(fmt.Errorf("executor refused attach on open escrow %s: %w", escrowID, err))
		}
		rpc.ReviveDoor()
		timer := time.NewTimer(min(doorRefusalRetryGap, wait))
		select {
		case <-ctx.Done():
			timer.Stop()
			return resp, err
		case <-timer.C:
		}
	}
}

func escrowOpen(br bridge.MainnetBridge, escrowID string) bool {
	settled, err := bridge.SettledWithin(br, escrowID, doorRefusalCheckTimeout)
	return err == nil && !settled
}

func fetchSignedPayloads(
	ctx context.Context,
	client *http.Client,
	rpc *transport.RPCClient,
	executorURL, requestPath, inferenceID, validatorAddress string,
	timestamp int64,
	epochID uint64,
	signature string,
	maxBytes int64,
) (*commonvalidation.PayloadResponse, error) {
	ctx, stopFetch := transport.WithPayloadFetchCancel(ctx)
	defer stopFetch()
	if rpc == nil || !rpc.Uses(transport.EndpointPayload) {
		return nil, errPayloadRPCUnavailable
	}
	start := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, payloadFetchHeaderTimeout)
	defer cancel()
	if err := rpc.WaitReady(waitCtx); err != nil {
		// The executor did not finish Attach within the header budget, so
		// the payload fetch got no response. A session this process already
		// closed returns before that budget and stays untagged.
		if payloadAttachTimedOut(ctx, waitCtx) {
			return nil, tagExecutorPayloadFault(err)
		}
		if payloadAttachInterrupted(ctx, waitCtx, rpc) {
			return nil, payloadFetchInterruptedError{error: err}
		}
		return nil, err
	}
	req := &rpcpb.GetPayloadRequest{
		InferenceId:      inferenceID,
		ValidatorAddress: validatorAddress,
		Timestamp:        timestamp,
		EpochId:          epochID,
		Signature:        []byte(signature), // HTTP Authorization header text
	}
	deadline := start.Add(payloadFetchHeaderTimeout)
	for {
		resp, err := fetchPayloadsRPCWithRetry(ctx, rpc, req, maxBytes)
		if err == nil || !errors.Is(err, transport.ErrPeerNotReady) || ctx.Err() != nil || transport.OutboundPeersReleased() || rpc.DoorRefused() {
			return resp, err
		}
		// The executor dropped the call and has not re-Attached. Like a
		// silent executor above, it has until the header budget runs out,
		// counted from the start of the fetch.
		if !time.Now().Before(deadline) {
			return nil, tagExecutorPayloadFault(err)
		}
		readyCtx, cancelReady := context.WithDeadline(ctx, deadline)
		werr := rpc.WaitReady(readyCtx)
		timedOut := werr != nil && payloadAttachTimedOut(ctx, readyCtx) && !rpc.DoorRefused()
		interrupted := werr != nil && payloadAttachInterrupted(ctx, readyCtx, rpc)
		cancelReady()
		if werr != nil {
			if timedOut {
				return nil, tagExecutorPayloadFault(err)
			}
			if interrupted {
				return nil, payloadFetchInterruptedError{error: err}
			}
			return nil, err
		}
	}
}

// payloadAttachTimedOut reports that the handshake wait expired while this
// validation is still running. A cancelled caller or a released peer
// generation is this process stopping, not an executor that stayed silent.
func payloadAttachTimedOut(ctx, waitCtx context.Context) bool {
	return waitCtx.Err() != nil && ctx.Err() == nil && !transport.OutboundPeersReleased()
}

// payloadAttachInterrupted reports a readiness wait cut by the caller's deadline without a known door refusal or local peer release.
func payloadAttachInterrupted(ctx, waitCtx context.Context, rpc *transport.RPCClient) bool {
	return ctx.Err() == context.DeadlineExceeded && waitCtx.Err() == context.DeadlineExceeded &&
		!transport.OutboundPeersReleased() && !rpc.DoorRefused()
}

func payloadResponseFromRPC(resp *rpcpb.GetPayloadResponse, err error) (*commonvalidation.PayloadResponse, error) {
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeNotFound:
			return nil, fmt.Errorf("payload not found on executor: %w", commonvalidation.ErrPayloadGone)
		case connect.CodeResourceExhausted:
			// The read cap and a 429 share this code. Only an oversized body
			// is "too large". A 429, including escrow_lookup_limited, is the
			// caller's rate. It is not a statement about the payload.
			status, _, _, ok := transport.ConnectApplicationStatus(err)
			if ok && status == http.StatusRequestEntityTooLarge {
				return nil, fmt.Errorf("%w: rpc read cap", commonvalidation.ErrPayloadTooLarge)
			}
			return nil, fmt.Errorf("%w: %w", ErrPayloadRateLimited, err)
		default:
			return nil, err
		}
	}
	if resp == nil {
		return nil, fmt.Errorf("get payload: empty response")
	}
	return &commonvalidation.PayloadResponse{
		InferenceId:       resp.GetInferenceId(),
		PromptPayload:     resp.GetPromptPayload(),
		ResponsePayload:   resp.GetResponsePayload(),
		ExecutorSignature: resp.GetExecutorSignature(),
	}, nil
}

func fetchPayloadsHTTPWithRetry(
	ctx context.Context,
	client *http.Client,
	requestURL, validatorAddress string,
	timestamp int64,
	epochID uint64,
	signature string,
	maxBytes int64,
) (*commonvalidation.PayloadResponse, error) {
	var lastErr error
	for attempt := 1; attempt <= payloadFetchAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		payloadResp, err := commonvalidation.FetchPayloadsHTTP(
			ctx, client, requestURL, validatorAddress, timestamp, epochID, signature, maxBytes,
		)
		if err == nil {
			return payloadResp, nil
		}
		if errors.Is(err, commonvalidation.ErrPayloadGone) || errors.Is(err, commonvalidation.ErrPayloadTooLarge) {
			return nil, err
		}
		lastErr = err
		if attempt == payloadFetchAttempts {
			break
		}
		if err := sleepPayloadFetchRetry(ctx); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

// fetchPayloadsRPCWithRetry applies the same two-attempt pause as
// fetchPayloadsHTTPWithRetry to an answered GetPayload failure. GetPayload
// already retries an unanswered connection inside rpcRetry; those errors
// return here without starting that budget again.
func fetchPayloadsRPCWithRetry(
	ctx context.Context,
	rpc *transport.RPCClient,
	req *rpcpb.GetPayloadRequest,
	maxBytes int64,
) (*commonvalidation.PayloadResponse, error) {
	var lastErr error
	var priorRefusal error
	for attempt := 1; attempt <= payloadFetchAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, withPriorPayloadRefusal(ctx, err, priorRefusal)
		}
		resp, err := rpc.GetPayload(ctx, req, maxBytes)
		payloadResp, err := payloadResponseFromRPC(resp, err)
		if err == nil {
			return payloadResp, nil
		}
		if payloadRPCFetchDone(err) {
			return nil, withPriorPayloadRefusal(ctx, err, priorRefusal)
		}
		lastErr = err
		if attempt == payloadFetchAttempts {
			break
		}
		if ctx.Err() == nil && errors.Is(classifyPayloadFetchError(ctx, err), errExecutorPayloadFault) {
			priorRefusal = err
		}
		if err := sleepPayloadFetchRetry(ctx); err != nil {
			return nil, withPriorPayloadRefusal(ctx, err, priorRefusal)
		}
	}
	return nil, withPriorPayloadRefusal(ctx, lastErr, priorRefusal)
}

// payloadRPCFetchDone reports an error that must not be tried again at this
// layer: the payload is gone or oversize, the call was rate limited
// (fetchPayloadsWithRateLimitRetry owns that retry), or rpcRetry already
// spent its budget on an unanswered connection.
func payloadRPCFetchDone(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, commonvalidation.ErrPayloadGone) || errors.Is(err, commonvalidation.ErrPayloadTooLarge) || errors.Is(err, ErrPayloadRateLimited) {
		return true
	}
	return transport.IsRetryableNonInference(err)
}

// fetchPayloadsWithRateLimitRetry runs fetch, and after a 429 waits
// payloadRateLimitWait and runs it once more. The caller keeps its lease
// during the wait, so no sibling takes a second retry. A 429 on the retry
// is returned with errPayloadRateLimitRetried. A release of outbound peers
// ends the wait with an untagged error.
func fetchPayloadsWithRateLimitRetry(ctx context.Context, req devshardpkg.ValidateRequest, fetch func(context.Context) (*commonvalidation.PayloadResponse, error)) (*commonvalidation.PayloadResponse, error) {
	resp, err := fetch(ctx)
	if !errors.Is(err, ErrPayloadRateLimited) {
		return resp, err
	}
	priorRefusal := err
	wait := payloadRateLimitWait(err)
	observability.Log(ctx, observability.LevelWarn, "payload fetch rate limited; retrying once",
		observability.StageValidationStarted, observability.WhereRuntimeValidate, req.EscrowID, observability.ReasonRateLimited, err,
		"inference_id", req.InferenceID,
		"executor_address", req.ExecutorAddress,
		"wait", wait.String())
	waitCtx, stop := transport.WithPayloadFetchCancel(ctx)
	waitErr := sleepPayloadFetch(waitCtx, wait)
	stop()
	if waitErr != nil {
		return nil, withPriorPayloadRefusal(ctx, fmt.Errorf("rate limit retry wait: %w", waitErr), priorRefusal)
	}
	resp, err = fetch(ctx)
	if errors.Is(err, ErrPayloadRateLimited) {
		return nil, withPriorPayloadRefusal(ctx, fmt.Errorf("%w: %w", errPayloadRateLimitRetried, err), priorRefusal)
	}
	return resp, withPriorPayloadRefusal(ctx, err, priorRefusal)
}

// payloadRateLimitWait is payloadRateLimitRetryDelay, or the lookup window
// for escrow_lookup_limited, or the executor's Retry-After when that is
// longer, capped at payloadRateLimitRetryMaxDelay.
func payloadRateLimitWait(err error) time.Duration {
	wait := payloadRateLimitRetryDelay
	if transport.IsEscrowLookupLimitedError(err) && payloadEscrowLookupRetryDelay > wait {
		wait = payloadEscrowLookupRetryDelay
	}
	if ra := transport.ConnectRetryAfter(err); ra > wait {
		wait = ra
	}
	if wait > payloadRateLimitRetryMaxDelay {
		wait = payloadRateLimitRetryMaxDelay
	}
	return wait
}

func sleepPayloadFetchRetry(ctx context.Context) error {
	return sleepPayloadFetch(ctx, payloadFetchRetryBackoff)
}

func sleepPayloadFetch(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	select {
	case <-ctx.Done():
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func classifyExecuteValidationErr(err error) error {
	if err == nil || errors.Is(err, devshardpkg.ErrValidationDeferred) {
		return err
	}
	var classified *observability.ClassifiedError
	if errors.As(err, &classified) {
		return err
	}
	msg := err.Error()
	switch {
	case errors.Is(err, io.EOF) || strings.Contains(msg, "read"):
		return observability.Classify(observability.ReasonValidationReadErr, observability.WhereRuntimeValidate, err)
	case strings.Contains(msg, "unmarshal") || strings.Contains(msg, "parse validation"):
		return observability.Classify(observability.ReasonValidationParseErr, observability.WhereRuntimeValidate, err)
	default:
		return observability.Classify(observability.ReasonValidateErr, observability.WhereRuntimeValidate, err)
	}
}

// abciOutOfGas is how a query out-of-gas panic reaches the client over the
// CometBFT ABCI fallback: the store's ErrorOutOfGas{Descriptor} wrapped as ErrPanic.
var abciOutOfGas = regexp.MustCompile(`\{[A-Za-z]+\}: panic`)

func queryOutOfGas(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "Query gas limit exceeded") || abciOutOfGas.MatchString(msg)
}
