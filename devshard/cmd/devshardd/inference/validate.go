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
	"strconv"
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
)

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

// See devshard/docs/devshardd-inference.md#payload-fetch.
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
		if queryOutOfGas(err) {
			return nil, nil, tagExecutorPayloadFault(err)
		}
		return nil, nil, err
	}
	if strings.TrimSpace(executorInfo.URL) == "" {
		return nil, nil, tagExecutorPayloadFault(fmt.Errorf("executor has no URL"))
	}

	validatorAddress := recorder.GetAccountAddress()
	var rpc *transport.RPCClient
	if rpcFor != nil {
		rpc = rpcFor(executorInfo.URL, req.ExecutorAddress, req.EscrowID)
	}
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
		return nil, nil, tagExecutorPayloadFault(fmt.Errorf("verify executor signature: %w", err))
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
		return tagExecutorPayloadFault(fmt.Errorf("%w: served view: %w", commonvalidation.ErrHashMismatch, err))
	}
	servedHash := sha256.Sum256(served)
	if !bytes.Equal(servedHash[:], req.ServedHash) {
		return tagExecutorPayloadFault(fmt.Errorf("%w: served expected %x got %x", commonvalidation.ErrHashMismatch, req.ServedHash, servedHash[:]))
	}
	return nil
}

const payloadFetchAttempts = 2

// See devshard/docs/devshardd-inference.md#payload-fetch.
const payloadFetchTimeout = 30 * time.Second

var payloadFetchHeaderTimeout = 10 * time.Second

var payloadFetchRetryBackoff = 500 * time.Millisecond

var (
	payloadRateLimitRetryDelay    = 30 * time.Second
	payloadEscrowLookupRetryDelay = time.Minute
	payloadRateLimitRetryMaxDelay = time.Minute
)

// The executor controls the URL this client dials, so the dialer carries the SSRF guard of common/httpguard.
func newPayloadFetchClient() *http.Client {
	transport := cloneHTTPTransport()
	transport.ResponseHeaderTimeout = payloadFetchHeaderTimeout
	transport.TLSHandshakeTimeout = payloadFetchHeaderTimeout
	transport.DialContext = (&net.Dialer{
		Timeout:   payloadFetchHeaderTimeout,
		KeepAlive: 30 * time.Second,
		Control:   httpguard.DialControl,
	}).DialContext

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

var errPayloadRPCUnavailable = errors.New("payload is served over Connect; the HTTP payload route is retired")

// See devshard/docs/devshardd-inference.md#rate-limits-are-not-verdicts.
var ErrPayloadRateLimited = errors.New("payload fetch rate limited")

var errPayloadRateLimitRetried = errors.New("still rate limited after retry")

// See devshard/docs/devshardd-inference.md#fault-attribution.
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
	doorRefusalCheckTimeout = 5 * time.Second
	doorRefusalRetryGap     = 250 * time.Millisecond
)

// See devshard/docs/devshardd-inference.md#refused-attach-door.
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
		if payloadAttachTimedOut(ctx, waitCtx) {
			return nil, attachTimeoutError(rpc, err)
		}
		return nil, err
	}
	req := &rpcpb.GetPayloadRequest{
		InferenceId:      inferenceID,
		ValidatorAddress: validatorAddress,
		Timestamp:        timestamp,
		EpochId:          epochID,
		Signature:        []byte(signature),
	}
	deadline := start.Add(payloadFetchHeaderTimeout)
	for {
		resp, err := fetchPayloadsRPCWithRetry(ctx, rpc, req, maxBytes)
		if err == nil || !errors.Is(err, transport.ErrPeerNotReady) || ctx.Err() != nil || transport.OutboundPeersReleased() || rpc.DoorRefused() {
			return resp, err
		}
		if !time.Now().Before(deadline) {
			return nil, attachTimeoutError(rpc, err)
		}
		readyCtx, cancelReady := context.WithDeadline(ctx, deadline)
		werr := rpc.WaitReady(readyCtx)
		timedOut := werr != nil && payloadAttachTimedOut(ctx, readyCtx) && !rpc.DoorRefused()
		cancelReady()
		if werr != nil {
			if timedOut {
				return nil, attachTimeoutError(rpc, err)
			}
			return nil, err
		}
	}
}

func attachTimeoutError(rpc *transport.RPCClient, err error) error {
	wait, isLimited := rpc.AttachRateLimited()
	if !isLimited {
		return tagExecutorPayloadFault(err)
	}
	refusal := connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("attach: %v", err))
	refusal.Meta().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
	return fmt.Errorf("%w: %w", ErrPayloadRateLimited, refusal)
}

func payloadAttachTimedOut(ctx, waitCtx context.Context) bool {
	return waitCtx.Err() != nil && ctx.Err() == nil && !transport.OutboundPeersReleased()
}

func payloadResponseFromRPC(resp *rpcpb.GetPayloadResponse, err error) (*commonvalidation.PayloadResponse, error) {
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeNotFound:
			return nil, fmt.Errorf("payload not found on executor: %w", commonvalidation.ErrPayloadGone)
		case connect.CodeResourceExhausted:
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

func fetchPayloadsRPCWithRetry(
	ctx context.Context,
	rpc *transport.RPCClient,
	req *rpcpb.GetPayloadRequest,
	maxBytes int64,
) (*commonvalidation.PayloadResponse, error) {
	var lastErr error
	for attempt := 1; attempt <= payloadFetchAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := rpc.GetPayload(ctx, req, maxBytes)
		payloadResp, err := payloadResponseFromRPC(resp, err)
		if err == nil {
			return payloadResp, nil
		}
		if payloadRPCFetchDone(err) {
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

func payloadRPCFetchDone(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, commonvalidation.ErrPayloadGone) || errors.Is(err, commonvalidation.ErrPayloadTooLarge) || errors.Is(err, ErrPayloadRateLimited) {
		return true
	}
	return transport.IsRetryableNonInference(err)
}

// See devshard/docs/devshardd-inference.md#rate-limits-are-not-verdicts.
func fetchPayloadsWithRateLimitRetry(ctx context.Context, req devshardpkg.ValidateRequest, fetch func(context.Context) (*commonvalidation.PayloadResponse, error)) (*commonvalidation.PayloadResponse, error) {
	resp, err := fetch(ctx)
	if !errors.Is(err, ErrPayloadRateLimited) {
		return resp, err
	}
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
		return nil, fmt.Errorf("rate limit retry wait: %w", waitErr)
	}
	resp, err = fetch(ctx)
	if errors.Is(err, ErrPayloadRateLimited) {
		return nil, fmt.Errorf("%w: %w", errPayloadRateLimitRetried, err)
	}
	return resp, err
}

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

var abciOutOfGas = regexp.MustCompile(`\{[A-Za-z]+\}: panic`)

func queryOutOfGas(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "Query gas limit exceeded") || abciOutOfGas.MatchString(msg)
}
