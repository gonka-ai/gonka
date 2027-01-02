package inference

import (
	"bytes"
	"common/chain"
	"common/completionapi"
	commonvalidation "common/validation"
	"context"
	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/logging"
	"devshard/observability"
	"devshard/signing"
	"devshard/storage"
	"devshard/transport"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/productscience/inference/x/inference/types"
)

type leaseOps interface {
	Acquire(ctx context.Context, escrowId string, inferenceId uint64, epochId uint64, owner storage.LeaseOwner) (bool, error)
	DescribeLease(ctx context.Context, escrowId string, inferenceId, epochId uint64) (storage.LeaseInfo, bool, error)
	SetResult(ctx context.Context, escrowId string, inferenceId, epochId uint64, status storage.LeaseStatus, owner storage.LeaseOwner) error
	OwnsPendingLease(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) (bool, error)
	Release(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) error
}

type acquireKey struct {
	escrowID    string
	inferenceID uint64
}

type Validator struct {
	bridge                  bridge.MainnetBridge
	recorder                PayloadAuthClient
	engine                  *Engine
	phase                   *chain.Phase
	boundVersion            string
	chainParams             ChainParamsProvider
	thresholds              ValidationThresholdResolver
	vocabularySizes         VocabularyResolver
	voteFalseOnFetchFailure bool
	payloadHTTPClient       *http.Client
	payloadSigner           signing.Signer
	rpcEndpoints            transport.EndpointSet
	payloadRPCMu            sync.Mutex
	payloadRPCs             map[string]payloadRPCEntry
	payloadRPCSwept         uint64
	fetchPayloads           payloadFetchFunc
	executeML               mlExecuteFunc
	closeUncachedRPC        func(*transport.RPCClient)
}

type payloadRPCEntry struct {
	rpc   *transport.RPCClient
	epoch uint64
}

type payloadFetchFunc func(ctx context.Context, req devshardpkg.ValidateRequest, inferenceID string, epochID uint64) ([]byte, []byte, error)

type mlExecuteFunc func(ctx context.Context, model, escrowID string, body []byte) (*http.Response, error)

func NewValidator(
	br bridge.MainnetBridge,
	recorder PayloadAuthClient,
	engine *Engine,
	phase *chain.Phase,
	boundVersion string,
	chainParams ChainParamsProvider,
	thresholds ValidationThresholdResolver,
	vocabularySizes VocabularyResolver,
	voteFalseOnFetchFailure bool,
) *Validator {
	return &Validator{
		bridge:                  br,
		recorder:                recorder,
		engine:                  engine,
		phase:                   phase,
		boundVersion:            boundVersion,
		chainParams:             chainParams,
		thresholds:              thresholds,
		vocabularySizes:         vocabularySizes,
		voteFalseOnFetchFailure: voteFalseOnFetchFailure,
		payloadHTTPClient:       newPayloadFetchClient(),
	}
}

func (v *Validator) CanValidate(model string) bool {
	return v.engine == nil || v.engine.creditAvailable(model)
}

func (v *Validator) Validate(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
	if !v.CanValidate(req.Model) {
		return nil, devshardpkg.ErrValidationDeferred
	}
	inferenceID := strconv.FormatUint(req.InferenceID, 10)

	epochID := resolveValidationEpoch(v.phase, req.EpochID)
	promptPayload, responsePayload, err := v.fetchPayloadsFor(ctx, req, inferenceID, epochID)
	if err != nil {
		if verdict := executorFaultVerdict(ctx, v.phase, req, epochID, err, v.voteFalseOnFetchFailure); verdict != nil {
			return verdict, nil
		}
		if errors.Is(err, ErrPayloadRateLimited) {
			return nil, observability.Classify(observability.ReasonRateLimited, observability.WhereRuntimeValidate, fmt.Errorf("fetch payloads from executor: %w", err))
		}
		if errors.Is(err, commonvalidation.ErrPayloadGone) {
			logging.Info("devshard validation skipped: payload pruned on executor",
				types.Validation,
				"inferenceId", inferenceID,
				"executor", req.ExecutorAddress,
				"epoch", epochID,
			)
			return nil, fmt.Errorf("%w: %v", devshardpkg.ErrValidationSkipped, err)
		}
		return nil, observability.Classify(observability.ReasonPayloadFetchErr, observability.WhereRuntimeValidate, fmt.Errorf("fetch payloads from executor: %w", err))
	}

	if _, err := completionapi.ModifyRequestBodyWithLogprobsMode(promptPayload, int32(req.InferenceID), v.chainParams.LogprobsMode()); err != nil {
		tagged := tagExecutorPayloadFault(err)
		if verdict := executorFaultVerdict(ctx, v.phase, req, epochID, tagged, v.voteFalseOnFetchFailure); verdict != nil {
			return verdict, nil
		}
		return nil, observability.Classify(observability.ReasonValidationBuildErr, observability.WhereRuntimeValidate, fmt.Errorf("modify request body for validation: %w", err))
	}
	if _, err := commonvalidation.UnmarshalResponsePayload(responsePayload); err != nil {
		tagged := tagExecutorPayloadFault(err)
		if verdict := executorFaultVerdict(ctx, v.phase, req, epochID, tagged, v.voteFalseOnFetchFailure); verdict != nil {
			return verdict, nil
		}
		return nil, observability.Classify(observability.ReasonOriginalParseErr, observability.WhereRuntimeValidate, fmt.Errorf("parse original response: %w", err))
	}

	result, err := commonvalidation.ExecuteValidationWithPolicy(
		ctx,
		inferenceID,
		promptPayload,
		responsePayload,
		func(ctx context.Context, body []byte) (*http.Response, error) {
			return v.executeMLRequest(ctx, req.Model, req.EscrowID, body)
		},
		req.InputTokens, req.OutputTokens,
		v.chainParams.LogprobsMode(),
		v.vocabularySizes.Resolve(ctx, epochID, req.Model),
		commonvalidation.DefaultShortOutputScoringPolicy.ForModel(req.Model),
	)
	if err != nil {
		return nil, classifyExecuteValidationErr(err)
	}

	valid, err := evaluateValidationResult(ctx, result, epochID, req.Model, v.thresholds)
	if err != nil {
		return nil, observability.Classify(observability.ReasonValidationBuildErr, observability.WhereRuntimeValidate,
			fmt.Errorf("evaluate validation result: %w", err))
	}
	return &devshardpkg.ValidateResult{Valid: valid}, nil
}

func (v *Validator) fetchPayloadsFor(ctx context.Context, req devshardpkg.ValidateRequest, inferenceID string, epochID uint64) ([]byte, []byte, error) {
	if v.fetchPayloads != nil {
		return v.fetchPayloads(ctx, req, inferenceID, epochID)
	}
	var uncached *transport.RPCClient
	defer func() {
		if uncached == nil {
			return
		}
		closeRPC := (*transport.RPCClient).Close
		if v.closeUncachedRPC != nil {
			closeRPC = v.closeUncachedRPC
		}
		closeRPC(uncached)
	}()
	return fetchPayloadsFromExecutor(
		ctx, v.bridge, v.recorder, req, inferenceID, epochID,
		devshardpkg.VersionedSessionPayloadPath(v.boundVersion, req.EscrowID),
		v.payloadHTTPClient,
		func(executorURL, executorAddr, escrowID string) *transport.RPCClient {
			rpc, cached := v.payloadRPC(executorURL, executorAddr, escrowID, epochID)
			if !cached {
				uncached = rpc
			}
			return rpc
		},
	)
}

func (v *Validator) SetPayloadRPC(signer signing.Signer, endpoints transport.EndpointSet) {
	if v == nil {
		return
	}
	v.payloadSigner = signer
	v.rpcEndpoints = endpoints
}

func (v *Validator) ClosePayloadClients() {
	if v == nil {
		return
	}
	v.payloadRPCMu.Lock()
	defer v.payloadRPCMu.Unlock()
	for k, e := range v.payloadRPCs {
		e.rpc.Close()
		delete(v.payloadRPCs, k)
	}
}

// See devshard/docs/devshardd-inference.md#leases.
func (v *Validator) sweepPayloadRPCsLocked(epochID uint64) {
	current := epochID
	if v.phase != nil {
		current = max(current, v.phase.EpochID())
	}
	if current <= v.payloadRPCSwept {
		return
	}
	v.payloadRPCSwept = current
	for k, e := range v.payloadRPCs {
		if e.epoch+2 <= current {
			e.rpc.Close()
			delete(v.payloadRPCs, k)
		}
	}
}

func (v *Validator) payloadRPC(executorURL, executorAddr, escrowID string, epochID uint64) (*transport.RPCClient, bool) {
	if v == nil || v.payloadSigner == nil || !v.rpcEndpoints.Has(transport.EndpointPayload) {
		return nil, false
	}
	executorURL = strings.TrimSpace(executorURL)
	executorAddr = strings.TrimSpace(executorAddr)
	escrowID = strings.TrimSpace(escrowID)
	if executorURL == "" || executorAddr == "" || escrowID == "" {
		return nil, false
	}
	key := executorAddr + "\x00" + executorURL + "\x00" + escrowID
	v.payloadRPCMu.Lock()
	defer v.payloadRPCMu.Unlock()
	v.sweepPayloadRPCsLocked(epochID)
	if e, ok := v.payloadRPCs[key]; ok {
		return e.rpc, true
	}
	cfg := transport.DefaultClientConfig()
	cfg.RoutePrefix = devshardpkg.VersionedRoutePrefix(v.boundVersion)
	cfg.QueryTimeout = payloadFetchTimeout
	httpClient := transport.NewHTTPClient(executorURL, escrowID, v.payloadSigner, cfg)
	selected := transport.SelectTransport(httpClient, executorAddr, v.rpcEndpoints, nil)
	rpc, ok := selected.(*transport.RPCClient)
	if !ok || rpc == nil || !rpc.Uses(transport.EndpointPayload) {
		return nil, false
	}
	if epochID+2 <= v.payloadRPCSwept {
		return rpc, false
	}
	if v.payloadRPCs == nil {
		v.payloadRPCs = make(map[string]payloadRPCEntry)
	}
	v.payloadRPCs[key] = payloadRPCEntry{rpc: rpc, epoch: epochID}
	return rpc, true
}

const executorPayloadUnavailableReason = "executor_payload_unavailable"

// See devshard/docs/devshardd-inference.md#fault-attribution.
func resolveValidationEpoch(phase *chain.Phase, reqEpoch uint64) uint64 {
	if reqEpoch != 0 {
		return reqEpoch
	}
	return phase.EpochID()
}

const maxVerdictCauseBytes = 512

// See devshard/docs/devshardd-inference.md#fault-attribution.
func executorFaultVerdict(ctx context.Context, phase *chain.Phase, req devshardpkg.ValidateRequest, epochID uint64, err error, enabled bool) *devshardpkg.ValidateResult {
	if !enabled || err == nil || ctx.Err() != nil {
		return nil
	}
	inWindow := true
	if phase != nil {
		inWindow = phase.EpochID() <= epochID+1
	}
	reason := observability.ReasonPayloadFetchErr
	switch {
	case errors.Is(err, commonvalidation.ErrPayloadGone):
		if !inWindow {
			return nil
		}
		reason = observability.ReasonPayloadNotFound
	case errors.Is(err, commonvalidation.ErrPayloadTooLarge):
		reason = observability.ReasonPayloadTooLarge
	case errors.Is(err, errExecutorPayloadFault):
		if errors.Is(err, ErrPayloadRateLimited) {
			reason = observability.ReasonRateLimited
		}
	default:
		return nil
	}

	cause := truncateCause(err.Error())

	observability.IncValidationExecutorFault(reason)
	observability.Log(ctx, observability.LevelWarn, "validation voting false: executor payload unavailable",
		observability.StageValidationFinished, observability.WhereRuntimeValidate, req.EscrowID, reason, nil,
		"inference_id", req.InferenceID,
		"executor_address", req.ExecutorAddress,
		"epoch_id", epochID,
		"cause", cause,
	)
	return &devshardpkg.ValidateResult{
		Valid:  false,
		Reason: executorPayloadUnavailableReason,
		Details: []any{
			"cause", cause,
			"classified_reason", string(reason),
		},
	}
}

func truncateCause(s string) string {
	if len(s) <= maxVerdictCauseBytes {
		return s
	}
	return s[:maxVerdictCauseBytes] + "...(truncated)"
}

func evaluateValidationResult(
	ctx context.Context,
	result commonvalidation.ValidationResult,
	epochID uint64,
	model string,
	thresholds ValidationThresholdResolver,
) (bool, error) {
	switch r := result.(type) {
	case *commonvalidation.SimilarityValidationResult:
		threshold, err := thresholds.Resolve(ctx, epochID, model)
		if err != nil {
			return false, err
		}
		return commonvalidation.SimilarityPassesThreshold(r.Value, threshold), nil
	case *commonvalidation.DifferentLengthValidationResult,
		*commonvalidation.DifferentTokensValidationResult,
		*commonvalidation.InvalidInferenceResult:
		return false, nil
	default:
		return false, fmt.Errorf("unknown validation result type %T", result)
	}
}

func (v *Validator) executeMLRequest(ctx context.Context, model, escrowID string, body []byte) (*http.Response, error) {
	if v.executeML != nil {
		return v.executeML(ctx, model, escrowID, body)
	}
	resp, err := v.engine.doWithLockedNode(ctx, observability.PathValidate, model, escrowID, noRoute, func(endpoint string) (*http.Response, error) {
		url := endpoint + "/v1/chat/completions"
		httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if reqErr == nil && (httpReq.URL.Host == "" || (httpReq.URL.Scheme != "http" && httpReq.URL.Scheme != "https")) {
			reqErr = fmt.Errorf("invalid ML node HTTP endpoint %q", endpoint)
		}
		if reqErr != nil {
			return nil, observability.Classify(observability.ReasonApplicationErr, observability.WhereEngineMLNodeCall, reqErr)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		observability.InjectRequestContext(ctx, httpReq.Header)
		observability.AttachRequestID(httpReq)
		resp, doErr := v.engine.httpClient.Do(httpReq)
		if doErr != nil || resp.StatusCode != http.StatusOK {
			return resp, doErr
		}
		body, readErr := io.ReadAll(completionapi.NewCappedResponseReader(resp.Body))
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		statusCode, body, streamErr := commonvalidation.NormalizeReplayStream(resp.StatusCode, body)
		if streamErr != nil {
			logging.Warn("validator replay stream failed on ML node", "endpoint", endpoint, "error", streamErr)
			return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(bytes.NewReader(nil))}, nil
		}
		resp.StatusCode = statusCode
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp, nil
	})
	if err != nil {
		return nil, fmt.Errorf("validate inference: %w", err)
	}
	return resp, nil
}

var _ devshardpkg.ValidationEngine = (*Validator)(nil)

// See devshard/docs/devshardd-inference.md#leases.
type LeaseValidator struct {
	validator devshardpkg.ValidationEngine
	phase     *chain.Phase
	leases    leaseOps
	owner     storage.LeaseOwner
	leaseTTL  time.Duration
	acquires  sync.Map
	results   validationResultCache
}

type acquireRec struct {
	epochID uint64
	at      time.Time
}

func NewLeaseValidator(v devshardpkg.ValidationEngine, phase *chain.Phase, leases leaseOps, owner storage.LeaseOwner, leaseTTL time.Duration) *LeaseValidator {
	if leaseTTL <= 0 {
		leaseTTL = 32 * time.Minute
	}
	return &LeaseValidator{
		validator: v,
		phase:     phase,
		leases:    leases,
		owner:     owner,
		leaseTTL:  leaseTTL,
	}
}

func (c *LeaseValidator) rememberAcquire(escrowID string, inferenceID, epochID uint64, at time.Time) {
	c.acquires.Store(acquireKey{escrowID: escrowID, inferenceID: inferenceID}, acquireRec{epochID: epochID, at: at})
}

func (c *LeaseValidator) forgetAcquire(escrowID string, inferenceID uint64) {
	c.acquires.Delete(acquireKey{escrowID: escrowID, inferenceID: inferenceID})
}

func (c *LeaseValidator) loadAcquire(escrowID string, inferenceID uint64) (acquireRec, bool) {
	v, ok := c.acquires.Load(acquireKey{escrowID: escrowID, inferenceID: inferenceID})
	if !ok {
		return acquireRec{}, false
	}
	rec, ok := v.(acquireRec)
	return rec, ok
}

func (c *LeaseValidator) CanValidate(model string) bool {
	return devshardpkg.CanValidate(c.validator, model)
}

func (c *LeaseValidator) Validate(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
	if !c.CanValidate(req.Model) {
		return nil, devshardpkg.ErrValidationDeferred
	}
	epochID := resolveValidationEpoch(c.phase, req.EpochID)
	acquired, err := c.leases.Acquire(ctx, req.EscrowID, req.InferenceID, epochID, c.owner)
	if err != nil {
		slog.Warn("devshardd: validation lease failed",
			"escrow", req.EscrowID, "inference", req.InferenceID, "error", err)
		return nil, fmt.Errorf("acquire validation: %w", err)
	} else if !acquired {
		return nil, c.describeConflict(ctx, req.EscrowID, req.InferenceID, epochID)
	}
	c.rememberAcquire(req.EscrowID, req.InferenceID, epochID, time.Now())

	if valid, reason, ok := c.results.get(req.EscrowID, req.InferenceID); ok {
		return &devshardpkg.ValidateResult{Valid: valid, Reason: reason}, nil
	}

	result, err := c.validator.Validate(ctx, req)
	if err != nil {
		c.releaseAndForget(ctx, req.EscrowID, req.InferenceID, epochID)
		return nil, err
	}
	c.results.put(req.EscrowID, req.InferenceID, result)
	return result, nil
}

// See devshard/docs/devshardd-inference.md#leases.
func (c *LeaseValidator) describeConflict(ctx context.Context, escrowID string, inferenceID, epochID uint64) error {
	conflict := &devshardpkg.LeaseConflict{}
	info, found, err := c.leases.DescribeLease(ctx, escrowID, inferenceID, epochID)
	switch {
	case err != nil:
		conflict.Detail = fmt.Sprintf("lease read failed: %v", err)
	case !found:
		conflict.Detail = devshardpkg.LeaseRowAbsentDetail
	default:
		conflict.Status = string(info.Status)
		conflict.Owner = info.InstanceAddr
		conflict.InstanceID = info.InstanceID
		conflict.Hostname = info.Hostname
		conflict.ClaimedAt = info.ClaimedAt
		conflict.Stale = info.Status == storage.LeaseStatusPending &&
			!info.ClaimedAt.IsZero() && time.Since(info.ClaimedAt) > c.leaseTTL
	}
	return conflict
}

// See devshard/docs/devshardd-inference.md#leases.
func (c *LeaseValidator) AllowValidationSubmit(ctx context.Context, escrowID string, inferenceID uint64) error {
	_, err := c.ensureLeaseStillValid(ctx, escrowID, inferenceID)
	return err
}

func (c *LeaseValidator) MarkValidationSubmitted(ctx context.Context, escrowID string, inferenceID uint64) error {
	rec, err := c.ensureLeaseStillValid(ctx, escrowID, inferenceID)
	if err != nil {
		c.forgetAcquire(escrowID, inferenceID)
		return err
	}
	err = c.leases.SetResult(ctx, escrowID, inferenceID, rec.epochID, storage.LeaseStatusSubmitted, c.owner)
	c.forgetAcquire(escrowID, inferenceID)
	if errors.Is(err, storage.ErrLeaseNotOwned) {
		return fmt.Errorf("%w: %v", devshardpkg.ErrValidationLeaseAbandoned, err)
	}
	return err
}

func (c *LeaseValidator) ReleaseValidationLease(ctx context.Context, escrowID string, inferenceID uint64) error {
	rec, ok := c.loadAcquire(escrowID, inferenceID)
	if !ok {
		return nil
	}
	releaseCtx, cancel := leaseReleaseContext(ctx)
	defer cancel()
	err := c.leases.Release(releaseCtx, escrowID, inferenceID, rec.epochID, c.owner)
	c.forgetAcquire(escrowID, inferenceID)
	return err
}

func (c *LeaseValidator) releaseAndForget(ctx context.Context, escrowID string, inferenceID, epochID uint64) {
	releaseCtx, cancel := leaseReleaseContext(ctx)
	defer cancel()
	if err := c.leases.Release(releaseCtx, escrowID, inferenceID, epochID, c.owner); err != nil {
		slog.Warn("devshardd: validation lease release failed",
			"escrow", escrowID, "inference", inferenceID, "error", err)
	}
	c.forgetAcquire(escrowID, inferenceID)
}

const leaseReleaseTimeout = 5 * time.Second

func leaseReleaseContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(parent), leaseReleaseTimeout)
}

func (c *LeaseValidator) ensureLeaseStillValid(ctx context.Context, escrowID string, inferenceID uint64) (acquireRec, error) {
	rec, ok := c.loadAcquire(escrowID, inferenceID)
	if !ok {
		return acquireRec{}, fmt.Errorf("%w: missing local acquire time", devshardpkg.ErrValidationLeaseAbandoned)
	}
	if time.Since(rec.at) > c.leaseTTL {
		slog.Info("devshardd: validation lease TTL exceeded; abandon submit",
			"escrow", escrowID, "inference", inferenceID, "lease_ttl", c.leaseTTL)
		return rec, fmt.Errorf("%w: %w", devshardpkg.ErrValidationLeaseAbandoned, devshardpkg.ErrValidationLeaseTTLExceeded)
	}
	owned, err := c.leases.OwnsPendingLease(ctx, escrowID, inferenceID, rec.epochID, c.owner)
	if err != nil {
		return rec, err
	}
	if !owned {
		slog.Info("devshardd: validation lease no longer owned; abandon submit",
			"escrow", escrowID, "inference", inferenceID)
		return rec, fmt.Errorf("%w: pending lease not owned", devshardpkg.ErrValidationLeaseAbandoned)
	}
	return rec, nil
}

var _ devshardpkg.ValidationEngine = (*LeaseValidator)(nil)
var _ devshardpkg.ValidationCompletionRecorder = (*LeaseValidator)(nil)
