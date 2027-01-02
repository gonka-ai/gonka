package inference

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"common/chain"
	mlnodeclient "common/nodemanager"
	mlnodegen "common/nodemanager/gen"
	"devshard"
	"devshard/observability"
	"devshard/storage"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const acquireTimeout = 2 * time.Second

const maxAcquireAttempts = 10

const fallbackSlotWait = 100 * time.Millisecond

const noSessionKey = ""

// See devshard/docs/devshardd-inference.md#node-acquisition-and-fallback.
type Engine struct {
	validationBudget            *validationBudget
	sharedCredits               storage.ValidationCreditStore
	participant                 string
	creditHold                  time.Duration
	creditMu                    sync.Mutex
	creditCache                 map[string]creditProbe
	mlClient                    *mlnodeclient.Client
	mgr                         *mlnodeclient.Manager
	capacity                    *mlnodeclient.Cache
	payloadStore                PayloadStore
	payloadRead                 PayloadReader
	httpClient                  *http.Client
	chainParams                 ChainParamsProvider
	phase                       *chain.Phase
	logprobsOptimizationEnabled bool
	vocabularySizes             VocabularyResolver
}

func NewEngine(
	mlClient *mlnodeclient.Client,
	mgr *mlnodeclient.Manager,
	capacity *mlnodeclient.Cache,
	payloadStore PayloadStore,
	chainParams ChainParamsProvider,
	phase *chain.Phase,
	logprobsOptimizationEnabled bool,
	vocabularySizes VocabularyResolver,
) *Engine {
	reader, _ := payloadStore.(PayloadReader)
	return &Engine{
		validationBudget:            newValidationBudget(defaultValidationCreditTTL),
		mlClient:                    mlClient,
		mgr:                         mgr,
		capacity:                    capacity,
		payloadStore:                payloadStore,
		payloadRead:                 reader,
		httpClient:                  NewNoRedirectClient(mlNodeHTTPTimeout),
		chainParams:                 chainParams,
		phase:                       phase,
		logprobsOptimizationEnabled: logprobsOptimizationEnabled,
		vocabularySizes:             vocabularySizes,
	}
}

// See devshard/docs/devshardd-inference.md#an-earlier-stored-response-wins.
func (e *Engine) Execute(ctx context.Context, req devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	return executeWithRecovery(ctx, req, e.payloadRead, e.phase.EpochID(), func(ctx context.Context) (*devshard.ExecuteResult, error) {
		result, err := executeInference(ctx, req, e.payloadStore, e.phase.EpochID(), func(ctx context.Context, model string, body []byte) (*http.Response, error) {
			return e.executeMLRequest(ctx, model, req.EscrowID, req.SessionKey, body)
		}, e.chainParams, e.logprobsOptimizationEnabled, func() int {
			return e.vocabularySize(ctx, req.Model)
		})
		if err == nil && result != nil && !result.PartialResponse {
			e.earnValidationCredit(ctx, req.Model)
		}
		return result, err
	})
}

func (e *Engine) vocabularySize(ctx context.Context, model string) int {
	if e.vocabularySizes == nil {
		return 0
	}
	return e.vocabularySizes.Resolve(ctx, e.phase.EpochID(), model)
}

func executeWithRecovery(
	ctx context.Context,
	req devshard.ExecuteRequest,
	reader PayloadReader,
	phaseEpoch uint64,
	run func(context.Context) (*devshard.ExecuteResult, error),
) (*devshard.ExecuteResult, error) {
	if req.Recovery == devshard.RecoveryNone {
		return run(ctx)
	}
	result, err := recoverStoredExecution(ctx, req, reader, phaseEpoch)
	if err != nil {
		return nil, err
	}
	if result != nil {
		observability.ObserveTokens(observability.PathExecute, "", observability.TokenKindPrompt, result.InputTokens)
		observability.ObserveTokens(observability.PathExecute, "", observability.TokenKindCompletion, result.OutputTokens)
		return result, nil
	}
	if req.Recovery == devshard.RecoveryStoredOnly {
		return nil, devshard.ErrNoStoredResponse
	}
	return run(ctx)
}

func (e *Engine) executeMLRequest(ctx context.Context, model, escrowID, sessionKey string, body []byte) (*http.Response, error) {
	if !validSessionKey(sessionKey) {
		sessionKey = noSessionKey
	}
	route := prefixRoute{sessionKey: sessionKey, hashes: prefixHashesFrom(ctx)}
	resp, err := e.doWithLockedNode(ctx, observability.PathExecute, model, escrowID, route, func(endpoint string) (_ *http.Response, err error) {
		callCtx, op := observability.Request.StartMLNodeCall(ctx, model, endpoint)
		defer op.FinishErr(&err)

		url := endpoint + "/v1/chat/completions"
		httpReq, reqErr := http.NewRequestWithContext(callCtx, http.MethodPost, url, bytes.NewReader(body))
		if reqErr != nil {
			return nil, observability.Classify(observability.ReasonApplicationErr, observability.WhereEngineMLNodeCall, reqErr)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if route.sessionKey != noSessionKey {
			httpReq.Header.Set("X-Session-Key", route.sessionKey)
		}
		if len(route.hashes) > 0 {
			httpReq.Header.Set("X-Prefix-Hashes", prefixHashesHeader(route.hashes))
		}
		observability.InjectRequestContext(callCtx, httpReq.Header)
		observability.AttachRequestID(httpReq)
		return e.httpClient.Do(httpReq)
	})
	if err != nil {
		return nil, fmt.Errorf("execute inference: %w", err)
	}
	return resp, nil
}

// See devshard/docs/devshardd-inference.md#node-acquisition-and-fallback.
// route carries the session key and prompt prefix hashes for node affinity.
func (e *Engine) doWithLockedNode(
	ctx context.Context,
	path observability.Path,
	model string,
	escrowID string,
	route prefixRoute,
	fn func(endpoint string) (*http.Response, error),
) (*http.Response, error) {
	credit, err := e.reserveValidationCredit(ctx, path, model)
	if err != nil {
		return nil, creditReserveError(ctx, err)
	}
	defer credit.refund()

	var excluded []string
	excludedSet := make(map[string]struct{})
	var lastErr error
	lastReason := observability.ReasonAcquireErr

	for attempt := 0; attempt < maxAcquireAttempts; attempt++ {
		if ctx.Err() != nil {
			lastReason = observability.ReasonTimeout
			return nil, observability.Classify(lastReason, observability.WhereEngineMLNodeCall, ctx.Err())
		}
		acq, err := e.acquireNode(ctx, model, excluded, escrowID, route)

		if err != nil {
			if ctx.Err() != nil {
				lastReason = observability.ReasonTimeout
				return nil, observability.Classify(lastReason, observability.WhereEngineMLNodeCall, ctx.Err())
			}
			if shouldFallback(err) {
				return e.doWithFallbackNodes(ctx, path, model, excludedSet, fn, err, credit)
			}

			lastReason = observability.ReasonAcquireErr
			observability.IncMLNodeAttempt(path, lastReason, "")
			lastErr = fmt.Errorf("acquire: %w", err)
			select {
			case <-ctx.Done():
				lastReason = observability.ReasonTimeout
				return nil, observability.Classify(lastReason, observability.WhereEngineMLNodeCall, ctx.Err())
			case <-time.After(2 * time.Second):
			}
			continue
		}

		if e.mgr != nil {
			e.mgr.Observe(model, acq.NodeId, acq.Endpoint)
		}

		started := time.Now()
		resp, httpErr := fn(acq.Endpoint)
		outcome := mlnodegen.ReleaseOutcome_SUCCESS

		lastReason = observability.ClassifyMLNodeHTTP(resp, httpErr, ctx.Err())
		observability.IncMLNodeAttempt(path, lastReason, acq.NodeId)
		observability.ObserveMLNodeCall(path, acq.NodeId, observability.MetricPhaseTotal, started)

		switch lastReason {
		case observability.ReasonTransportErr, observability.ReasonTimeout:
			outcome = mlnodegen.ReleaseOutcome_TRANSPORT_ERROR
			lastErr = httpErr
		case observability.ReasonHTTP5xx:
			if resp != nil {
				resp.Body.Close()
			}
			outcome = mlnodegen.ReleaseOutcome_TRANSPORT_ERROR
			if resp != nil {
				lastErr = fmt.Errorf("upstream status %d", resp.StatusCode)
			}
			resp = nil
		case observability.ReasonHTTP4xx:
		}

		if releaseErr := e.releaseNode(ctx, acq, outcome); releaseErr != nil {
			observability.IncMLNodeAttempt(path, observability.ReasonReleaseErr, acq.NodeId)
			if lastErr == nil {
				lastReason = observability.ReasonReleaseErr
				lastErr = fmt.Errorf("release: %w", releaseErr)
			}
		}

		if outcome == mlnodegen.ReleaseOutcome_SUCCESS {
			credit.spend()
			return resp, nil
		}

		if acq.NodeId != "" {
			excluded = append(excluded, acq.NodeId)
			excludedSet[acq.NodeId] = struct{}{}
		}
	}

	if lastErr == nil {
		lastErr = errors.New("no attempts made")
	}
	if lastReason == observability.ReasonOK {
		lastReason = observability.ReasonTransportErr
	}
	return nil, observability.Classify(lastReason, observability.WhereEngineMLNodeCall, lastErr)
}

func (e *Engine) acquireNode(
	ctx context.Context,
	model string,
	excluded []string,
	escrowID string,
	route prefixRoute,
) (_ *mlnodegen.AcquireMLNodeResponse, err error) {
	spanCtx, op := observability.Request.StartMLNodeAcquire(ctx, model, len(excluded))
	defer op.FinishErr(&err)

	acqCtx, cancel := context.WithTimeout(spanCtx, acquireTimeout)
	defer cancel()
	acq, err := e.mlClient.Acquire(acqCtx, model, excluded, escrowID, route.sessionKey, route.hashes)
	if err != nil {
		return nil, err
	}
	observability.Request.SetMLNode(op, acq.NodeId, acq.Endpoint, acq.LockId)
	return acq, nil
}

func (e *Engine) releaseNode(
	ctx context.Context,
	acq *mlnodegen.AcquireMLNodeResponse,
	outcome mlnodegen.ReleaseOutcome,
) (err error) {
	spanCtx, op := observability.Request.StartMLNodeRelease(ctx, acq.NodeId, acq.LockId, outcome.String())
	defer op.FinishErr(&err)
	return e.mlClient.Release(spanCtx, acq.LockId, outcome)
}

// See devshard/docs/devshardd-inference.md#node-acquisition-and-fallback.
func (e *Engine) doWithFallbackNodes(
	ctx context.Context,
	path observability.Path,
	model string,
	excluded map[string]struct{},
	fn func(endpoint string) (*http.Response, error),
	acquireErr error,
	credit *validationCredit,
) (*http.Response, error) {
	if e.mgr == nil {
		return nil, observability.Classify(
			observability.ReasonAcquireErr,
			observability.WhereEngineMLNodeCall,
			fmt.Errorf("acquire: %w", acquireErr),
		)
	}

	limit := e.capacity != nil && e.capacity.HasObservedCapacity()
	capacityExcluded := make(map[string]struct{})

	lastErr := fmt.Errorf("acquire: %w", acquireErr)
	lastReason := observability.ReasonAcquireErr

	for {
		if ctx.Err() != nil {
			lastReason = observability.ReasonTimeout
			return nil, observability.Classify(lastReason, observability.WhereEngineMLNodeCall, ctx.Err())
		}

		pickExcluded := excluded
		if limit && len(capacityExcluded) > 0 {
			pickExcluded = mergeExcluded(excluded, capacityExcluded)
		}

		endpoint, nodeID, ok := e.mgr.PickNode(model, pickExcluded)
		if !ok {
			if limit && len(capacityExcluded) > 0 {
				clear(capacityExcluded)
				select {
				case <-ctx.Done():
					lastReason = observability.ReasonTimeout
					return nil, observability.Classify(lastReason, observability.WhereEngineMLNodeCall, ctx.Err())
				case <-time.After(fallbackSlotWait):
				}
				continue
			}
			observability.IncMLNodeAttempt(path, lastReason, "")
			return nil, observability.Classify(
				lastReason,
				observability.WhereEngineMLNodeCall,
				fmt.Errorf("mlnode fallback: no cached nodes for model %q: %w", model, lastErr),
			)
		}

		acquired := false
		acquiredUnknown := false
		if limit {
			if _, known := e.capacity.Get(nodeID); known {
				if !e.capacity.TryAcquire(nodeID, model) {
					capacityExcluded[nodeID] = struct{}{}
					continue
				}
				acquired = true
			} else if !e.capacity.TryAcquireUnknown(nodeID, model) {
				capacityExcluded[nodeID] = struct{}{}
				continue
			} else {
				acquiredUnknown = true
			}
		}

		started := time.Now()
		resp, httpErr := fn(endpoint)
		if acquired {
			e.capacity.Release(nodeID, model)
		}
		if acquiredUnknown {
			e.capacity.ReleaseUnknown(nodeID, model)
		}
		lastReason = observability.ClassifyMLNodeHTTP(resp, httpErr, ctx.Err())
		observability.IncMLNodeAttempt(path, lastReason, nodeID)
		observability.ObserveMLNodeCall(path, nodeID, observability.MetricPhaseTotal, started)

		switch lastReason {
		case observability.ReasonTransportErr, observability.ReasonTimeout:
			lastErr = httpErr
			if lastErr == nil {
				lastErr = errors.New("mlnode fallback: transport error")
			}
			if nodeID != "" {
				excluded[nodeID] = struct{}{}
			}
			continue
		case observability.ReasonHTTP5xx:
			if resp != nil {
				resp.Body.Close()
			}
			if resp != nil {
				lastErr = fmt.Errorf("upstream status %d", resp.StatusCode)
			} else {
				lastErr = errors.New("mlnode fallback: upstream 5xx")
			}
			if nodeID != "" {
				excluded[nodeID] = struct{}{}
			}
			continue
		default:
			credit.spend()
			return resp, nil
		}
	}
}

func creditReserveError(ctx context.Context, err error) error {
	if errors.Is(err, devshard.ErrValidationDeferred) {
		return err
	}
	if ctx.Err() != nil {
		return observability.Classify(observability.ReasonTimeout, observability.WhereEngineMLNodeCall, ctx.Err())
	}
	return observability.Classify(observability.ReasonStorageErr, observability.WhereEngineMLNodeCall, fmt.Errorf("validation credit reserve: %w", err))
}

func mergeExcluded(a, b map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

// See devshard/docs/devshardd-inference.md#node-acquisition-and-fallback.
func shouldFallback(err error) bool {
	if mlnodeclient.IsUnavailable(err) {
		return true
	}
	return status.Code(err) == codes.DeadlineExceeded
}

var _ devshard.InferenceEngine = (*Engine)(nil)
