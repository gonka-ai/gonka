package transport

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"devshard"
	"devshard/heightsync"
	"devshard/logging"
	"devshard/observability"
	"devshard/storage"
	"devshard/types"
)

// InferenceSink is the SSE byte destination. HTTP uses Echo's Response
// (gzip middleware). RPC wraps a gzip.Writer that emits ChatFrames.
type InferenceSink interface {
	http.ResponseWriter
	http.Flusher
}

// InferenceCall is one Chat / HandleInference execution.
type InferenceCall struct {
	MempoolChunks bool
	SessionID     string
	Sender        string
	Body          []byte
	Source        string
	Evidence      *heightsync.RequestLegEvidence
	Sink          InferenceSink
	OnStreamStart func()
	Op            *observability.Operation
}

// ServeInference is the transport-neutral core behind POST .../chat/completions
// and SessionService.Chat. Callers enforce owner-only and supply a sink.
func (s *Server) ServeInference(ctx context.Context, call InferenceCall) error {
	if call.Sink == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "missing inference sink")
	}
	if !s.isOwner(call.Sender) {
		return observability.FailNoReceipt(ctx, s.host.EscrowID(),
			observability.ReasonOwnerErr, observability.WhereTransportHandleInference,
			"HandleInference: restricted to escrow owner", echo.NewHTTPError(http.StatusForbidden, "restricted to escrow owner"))
	}

	unwrapped, err := UnwrapInferenceRequestBody(call.Body)
	if err != nil {
		return observability.FailNoReceipt(ctx, s.host.EscrowID(),
			observability.ReasonParseErr, observability.WhereTransportHandleInference,
			"HandleInference: decode body", echo.NewHTTPError(http.StatusBadRequest, "decode body: "+err.Error()))
	}

	req, err := HostRequestFromJSON(unwrapped.Request)
	if err != nil {
		return observability.FailNoReceipt(ctx, s.host.EscrowID(),
			observability.ReasonDecodeErr, observability.WhereTransportHandleInference,
			"HandleInference: decode request", echo.NewHTTPError(http.StatusBadRequest, "decode request: "+err.Error()))
	}
	if call.Op != nil {
		if req.Payload != nil {
			observability.Request.SetModel(call.Op, req.Payload.Model)
		}
		observability.Request.SetNonce(call.Op, req.Nonce)
	}

	oracleHdr := s.latestOracleHeader(ctx)
	if s.pendingUntrustedBySession != nil {
		s.reconcilePendingUntrusted(call.SessionID, oracleHdr)
	}
	inboundVal := s.classifyInboundHeightSync(req.Nonce, unwrapped.HeightSync, oracleHdr)
	if inboundVal.Result == heightsync.ResultInvalidStaleOrigin {
		heightsync.IncStaleOriginRejected()
		logging.Warn("heightsync: invalid inbound anchor",
			heightsync.LogFieldSubsystem, "heightsync",
			heightsync.LogFieldDirection, "request",
			heightsync.LogFieldNonce, req.Nonce,
			heightsync.LogFieldPeerID, call.Sender,
			heightsync.LogFieldReason, inboundVal.Reason,
			heightsync.LogFieldClassification, string(inboundVal.Result),
		)
	}
	s.logInboundHeightSync(call.Sender, call.SessionID, req.Nonce, unwrapped.HeightSync, oracleHdr, inboundVal)
	s.recordInboundAnchorIfAnchor(call.Sender, unwrapped.HeightSync, call.Source, inboundVal)
	if inboundVal.Result == heightsync.ResultValidAnchor || inboundVal.Result == heightsync.ResultValidLazyAnchor {
		s.notePendingUntrustedInbound(call.SessionID, call.Sender, unwrapped.HeightSync, oracleHdr)
	}
	s.recordEnvelopeBinding(req, unwrapped.HeightSync, oracleHdr, call.Evidence)

	if req.Payload != nil && executorDropsPayload() {
		req.Payload = nil
	}
	resp, err := s.host.HandleRequest(ctx, req)
	if err != nil {
		reason, where := observability.ErrorReason(err, observability.ReasonHandleRequestErr, observability.WhereTransportHandleInference)
		if errors.Is(err, devshard.ErrRequestsDisabled) {
			logging.Debug("HandleInference: devshard_requests_enabled=false", "subsystem", "server")
			call.Sink.Header().Set(HeaderDevshardError, DevshardErrorRequestsDisabled)
			return observability.FailNoReceipt(ctx, s.host.EscrowID(), reason, where,
				"HandleInference: requests disabled", echo.NewHTTPError(http.StatusServiceUnavailable, err.Error()).SetInternal(err))
		}
		if errors.Is(err, storage.ErrStorageBusy) {
			call.Sink.Header().Set(HeaderDevshardError, DevshardErrorStorageBusy)
			return observability.FailNoReceipt(ctx, s.host.EscrowID(), reason, where,
				"HandleInference: storage busy", echo.NewHTTPError(http.StatusServiceUnavailable, err.Error()).SetInternal(err))
		}
		if errors.Is(err, types.ErrHeaderPending) {
			call.Sink.Header().Set(HeaderDevshardError, DevshardErrorHeaderPending)
			return observability.FailNoReceipt(ctx, s.host.EscrowID(), reason, where,
				"HandleInference: header pending", echo.NewHTTPError(http.StatusServiceUnavailable, err.Error()).SetInternal(err))
		}
		return observability.FailNoReceipt(ctx, s.host.EscrowID(), reason, where,
			"HandleInference: handle request", inferenceHTTPError(err))
	}
	s.recordForceRequestAnchorMissingIfApplicable(call.Sender, req.Nonce, unwrapped.HeightSync, call.Source)
	if call.Op != nil {
		observability.Request.SetInferenceID(call.Op, resp.InferenceID)
		observability.Request.SetInferenceResponse(call.Op, resp.Nonce, resp.ExecutionExpected, resp.CachedResponseBody != nil)
	}

	if err := s.waitInferenceResponseHold(ctx, req.Nonce); err != nil {
		logging.Debug("HandleInference: response hold ended without SSE",
			"subsystem", "transport", "nonce", req.Nonce, "error", err.Error())
		return err
	}

	if call.OnStreamStart != nil {
		call.OnStreamStart()
	}

	w := call.Sink
	receiptEvent := DevshardReceiptEvent{
		MempoolChunks:     call.MempoolChunks,
		StateSig:          resp.StateSig,
		StateHash:         resp.StateHash,
		Nonce:             resp.Nonce,
		Receipt:           resp.Receipt,
		ConfirmedAt:       resp.ConfirmedAt,
		ObservedHeight:    resp.ObservedHeight,
		ObservedBlockHash: resp.ObservedBlockHash,
	}
	if s.receiptDelay > 0 {
		timer := time.NewTimer(s.receiptDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			if resp.ExecutionJob != nil {
				s.host.ReleaseExecution(resp.InferenceID)
			}
			return nil
		case <-timer.C:
		}
	}
	receiptWrapper := map[string]interface{}{"devshard_receipt": receiptEvent}
	if s.heightSync != nil {
		schedK := s.heightSync.K()
		schedSlots := s.heightSync.SlotsNum()
		escrowH := s.host.HeightSyncEscrowHints(schedK, schedSlots)
		h := heightsync.DecideHints{
			Nonce:              req.Nonce,
			SessionStart:       req.Nonce == 1,
			ForceAnchor:        req.ForceHeightSyncAnchor && escrowH == nil,
			Escrow:             escrowH,
			OriginatorSenderID: s.host.Signer().Address(),
			Direction:          "response",
		}
		sec, dErr, oracleMiss := s.heightSync.Decide(ctx, h)
		if oracleMiss {
			heightsync.IncOracleFailure(s.host.Signer().Address())
		}
		if dErr != nil {
			logging.Debug("heightsync: outbound anchor error",
				heightsync.LogFieldSubsystem, "heightsync",
				heightsync.LogFieldNonce, req.Nonce,
				"error", dErr.Error())
			s.logOutboundHeightSync(nil, req.Nonce)
		} else if sec != nil {
			sec.Direction = "response"
			if s.attachResponseOriginSignature(sec, req.Nonce) {
				s.recordEnvelopeBindingResponse(req.Nonce, sec)
				receiptWrapper["height_sync"] = sec
				if resp.ExecutionJob != nil {
					if h, hash, ok := heightsync.SectionObserved(sec); ok {
						resp.ExecutionJob.ResponseEnvelopeHeight = h
						resp.ExecutionJob.ResponseEnvelopeHash = hash
					}
				}
				s.logOutboundHeightSync(sec, req.Nonce)
				s.recordOutboundAnchorIfAnchor(sec, call.Source)
			} else {
				s.logOutboundHeightSync(nil, req.Nonce)
			}
		} else {
			s.logOutboundHeightSync(nil, req.Nonce)
		}
	}
	// The receipt's ConfirmStart is already in the mempool, so a receipt the
	// client did not get still binds this host: execute without the client.
	if werr := writeSSEEvent(w, receiptWrapper); werr != nil {
		observability.RecordReceiptWriteFailure(ctx, s.host.EscrowID(), resp.InferenceID, resp.Nonce, observability.ReasonReceiptWriteErr, observability.WhereTransportWriteReceiptSSE)
		if resp.ExecutionJob != nil {
			s.host.RunExecutionDetached(ctx, resp.ExecutionJob)
		}
		return werr
	}
	if werr := flushSSENow(w); werr != nil {
		observability.RecordReceiptWriteFailure(ctx, s.host.EscrowID(), resp.InferenceID, resp.Nonce, observability.ReasonReceiptWriteErr, observability.WhereTransportWriteReceiptSSE)
		if resp.ExecutionJob != nil {
			s.host.RunExecutionDetached(ctx, resp.ExecutionJob)
		}
		return werr
	}

	finishReason := observability.ReasonOK
	var finishFailureWhere observability.Where

	if resp.CachedResponseBody != nil && resp.ExecutionJob == nil {
		if werr := replaySSEBody(w, resp.CachedResponseBody); werr != nil {
			observability.RecordReceiptNoExecutionInterrupted(ctx, s.host.EscrowID(), resp.InferenceID, resp.Nonce, observability.ReasonCachedReplayErr, observability.WhereRuntimeWriteClientResponse)
			return werr
		}
	} else if resp.ExecutionJob != nil {
		served := &servedStream{InferenceSink: w}
		resp.ExecutionJob.ResponseWriter = served
		execCtx, cancelExec := s.host.ExecutionContext(ctx)
		execResult, execErr := s.host.RunExecution(execCtx, resp.ExecutionJob)
		cancelExec()
		if execErr != nil {
			reason, where := observability.ErrorReason(execErr, observability.ReasonExecuteErr, observability.WhereHostExecute)
			if errors.Is(ctx.Err(), context.Canceled) {
				observability.RecordClientCancelledAfterReceipt(ctx, s.host.EscrowID(), resp.InferenceID, resp.Nonce, where)
				return nil
			}
			observability.RecordExecutionNoFinish(ctx, s.host.EscrowID(), resp.InferenceID, resp.Nonce, reason, where)
			logging.Error("deferred execution failed", "subsystem", "server", "error", execErr)
			// The receipt announced a devshard_meta tail, and without it the client
			// reads the stream as truncated. Send it when the stream is empty or
			// reached [DONE]. After an answer cut in the middle, the tail would make
			// the client bind that partial answer as complete, though no Finish was
			// signed over it. No Finish is recorded as published either way.
			if call.MempoolChunks && served.emptyOrDone() {
				return writeMempoolTail(w, s.host.MempoolTxs(), true)
			}
			return nil
		}
		if execResult != nil && execResult.PartialResponse {
			finishReason = observability.Reason(execResult.PartialResponseReason)
			if finishReason == "" {
				finishReason = observability.ReasonPartialResponseInterrupted
			}
			finishFailureWhere = observability.Where(execResult.PartialResponseWhere)
		}
	}

	tailErr := writeMempoolTail(w, s.host.MempoolTxs(), call.MempoolChunks)

	if s.gossip != nil && resp.StateSig != nil {
		go s.gossip.AfterRequest(context.Background(), resp.Nonce, resp.StateHash, resp.StateSig)
	}
	if s.gossip != nil && resp.StateSig == nil && len(resp.Mempool) > 0 {
		go s.gossip.BroadcastTxs(context.Background(), resp.Mempool)
	}

	switch {
	case resp.ExecutionExpected && resp.ExecutionJob != nil:
		observability.RecordFinishPublished(ctx, s.host.EscrowID(), resp.InferenceID, resp.Nonce, finishReason, finishFailureWhere)
	case resp.Receipt != nil:
		observability.RecordReceiptNoExecutionExpected(ctx, s.host.EscrowID(), resp.InferenceID, resp.Nonce, resp.ReceiptReason, observability.WhereHostSignReceipt)
	default:
		observability.RecordNoReceiptExpected(ctx, s.host.EscrowID(), resp.InferenceID, resp.Nonce, resp.ReceiptReason, observability.WhereHostSignReceipt)
	}

	if call.MempoolChunks {
		return tailErr
	}
	return nil
}

// servedStream is the sink an execution writes its answer to. It records
// whether anything was written and whether a line was data: [DONE], which the
// client reads as the end of a complete answer.
type servedStream struct {
	InferenceSink
	wrote bool
	done  bool
	line  []byte // the current line, kept up to two bytes past sseDoneLine
}

const sseDoneLine = "data: [DONE]"

func (s *servedStream) Write(p []byte) (int, error) {
	n, err := s.InferenceSink.Write(p)
	if n > 0 {
		s.wrote = true
	}
	for _, b := range p[:n] {
		switch {
		case b == '\n':
			s.done = s.done || string(s.line) == sseDoneLine || string(s.line) == sseDoneLine+"\r"
			s.line = s.line[:0]
		case len(s.line) < len(sseDoneLine)+2:
			s.line = append(s.line, b)
		}
	}
	return n, err
}

// emptyOrDone reports whether the client can count the stream complete:
// nothing was written, or the answer reached [DONE].
func (s *servedStream) emptyOrDone() bool { return !s.wrote || s.done }

func writeMempoolTail(w http.ResponseWriter, mempoolTxs []*types.DevshardTx, chunks bool) error {
	if chunks {
		mempoolTxs = sseTailBudget.transmissible(mempoolTxs)
	}
	for {
		count := len(mempoolTxs)
		if chunks {
			count = sseTailBudget.prefix(mempoolTxs)
		}
		mempoolBytes, err := DevshardTxsToBytes(mempoolTxs[:count])
		if err != nil {
			return err
		}
		mempoolTxs = mempoolTxs[count:]
		meta := DevshardMetaEvent{Mempool: mempoolBytes, More: len(mempoolTxs) != 0}
		if err := writeSSEEvent(w, map[string]DevshardMetaEvent{"devshard_meta": meta}); err != nil {
			return err
		}
		if !meta.More {
			return nil
		}
	}
}
