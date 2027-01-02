package observability

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type Service struct {
	request *RequestTracer
}

var Default = NewService()

var Request = Default.Request()

func NewService() *Service {
	return &Service{request: &RequestTracer{}}
}

func (s *Service) Request() *RequestTracer {
	if s == nil {
		return (&Service{request: &RequestTracer{}}).request
	}
	return s.request
}

type RequestTracer struct{}

func (*RequestTracer) StartRequest(ctx context.Context, method, route string) (context.Context, *Operation) {
	return StartOperation(
		ctx,
		tracerName.Server,
		spanName.Request,
		trace.SpanKindServer,
		[]attribute.KeyValue{
			attribute.String("http.method", method),
			attribute.String("http.route", route),
		},
		nil,
	)
}

func (*RequestTracer) StartInference(ctx context.Context, sessionID, model string) (context.Context, *Operation) {
	attrs := []attribute.KeyValue{}
	if sessionID != "" {
		attrs = append(attrs, attribute.String("session.id", sessionID))
	}
	if model != "" {
		attrs = append(attrs, attribute.String("model", model))
	}
	return StartOperation(
		ctx,
		tracerName.Host,
		spanName.Inference,
		trace.SpanKindInternal,
		attrs,
		modelMetric(model),
	)
}

func (*RequestTracer) StartMLNodeCall(ctx context.Context, model, nodeURL string) (context.Context, *Operation) {
	attrs := []attribute.KeyValue{}
	if model != "" {
		attrs = append(attrs, attribute.String("model", model))
	}
	if nodeURL != "" {
		attrs = append(attrs, attribute.String("mlnode.url", nodeURL))
	}
	return StartOperation(
		ctx,
		tracerName.Host,
		spanName.MLNode,
		trace.SpanKindClient,
		attrs,
		modelMetric(model),
	)
}

func (*RequestTracer) StartMLNodeAcquire(ctx context.Context, model string, excludedCount int) (context.Context, *Operation) {
	attrs := []attribute.KeyValue{
		attribute.Int("mlnode.excluded_count", excludedCount),
	}
	if model != "" {
		attrs = append(attrs, AttrModel.String(model))
	}
	return StartOperation(
		ctx,
		tracerName.Host,
		spanName.MLNodeAcquire,
		trace.SpanKindClient,
		attrs,
		modelMetric(model),
	)
}

func (*RequestTracer) StartMLNodeRelease(ctx context.Context, nodeID, lockID, outcome string) (context.Context, *Operation) {
	attrs := []attribute.KeyValue{}
	if nodeID != "" {
		attrs = append(attrs, AttrMLNodeID.String(nodeID))
	}
	if lockID != "" {
		attrs = append(attrs, AttrMLNodeLockID.String(lockID))
	}
	if outcome != "" {
		attrs = append(attrs, attribute.String("mlnode.release_outcome", outcome))
	}
	return StartOperation(
		ctx,
		tracerName.Host,
		spanName.MLNodeRelease,
		trace.SpanKindClient,
		attrs,
		nil,
	)
}

func (*RequestTracer) SetMLNode(op *Operation, nodeID, endpoint, lockID string) {
	attrs := make([]attribute.KeyValue, 0, 3)
	if nodeID != "" {
		attrs = append(attrs, AttrMLNodeID.String(nodeID))
	}
	if endpoint != "" {
		attrs = append(attrs, AttrMLNodeEndpoint.String(endpoint))
	}
	if lockID != "" {
		attrs = append(attrs, AttrMLNodeLockID.String(lockID))
	}
	op.SetAttributes(attrs...)
}

func (*RequestTracer) StartValidation(ctx context.Context, inferenceID, model string) (context.Context, *Operation) {
	attrs := []attribute.KeyValue{}
	if inferenceID != "" {
		attrs = append(attrs, attribute.String("inference.id", inferenceID))
	}
	if model != "" {
		attrs = append(attrs, attribute.String("model", model))
	}
	return StartOperation(
		ctx,
		tracerName.Host,
		spanName.Validation,
		trace.SpanKindInternal,
		attrs,
		modelMetric(model),
	)
}

func (*RequestTracer) SetHTTPStatus(op *Operation, status int) {
	op.SetAttributes(attribute.Int("http.status_code", status))
}

func (*RequestTracer) StartHandler(ctx context.Context, handlerName, sessionID string) (context.Context, *Operation) {
	attrs := []attribute.KeyValue{
		attribute.String("devshard.handler", handlerName),
	}
	if sessionID != "" {
		attrs = append(attrs, attribute.String("session.id", sessionID))
	}
	return StartOperation(
		ctx,
		tracerName.Server,
		spanID("devshardd.handler."+handlerName),
		trace.SpanKindInternal,
		attrs,
		nil,
	)
}

func (*RequestTracer) SetHTTPRequest(op *Operation, method, route, target, peerAddr string, contentLength int64) {
	attrs := make([]attribute.KeyValue, 0, 5)
	if method != "" {
		attrs = append(attrs, attribute.String("http.method", method))
	}
	if route != "" {
		attrs = append(attrs, attribute.String("http.route", route))
	}
	if target != "" {
		attrs = append(attrs, attribute.String("http.target", target))
	}
	if peerAddr != "" {
		attrs = append(attrs, attribute.String("peer.address", peerAddr))
	}
	if contentLength >= 0 {
		attrs = append(attrs, attribute.Int64("http.request_content_length", contentLength))
	}
	op.SetAttributes(attrs...)
}

func (*RequestTracer) SetSender(op *Operation, sender string) {
	if sender == "" {
		return
	}
	op.SetAttributes(attribute.String("sender", sender))
}

func (*RequestTracer) SetEscrowID(op *Operation, escrowID string) {
	if escrowID == "" {
		return
	}
	op.SetAttributes(AttrEscrowID.String(escrowID))
}

func (*RequestTracer) SetModel(op *Operation, model string) {
	if model == "" {
		return
	}
	op.SetAttributes(AttrModel.String(model))
}

func (*RequestTracer) SetInferenceID(op *Operation, inferenceID uint64) {
	op.SetAttributes(attribute.Int64("inference.id", int64(inferenceID)))
}

func (*RequestTracer) SetNonce(op *Operation, nonce uint64) {
	op.SetAttributes(AttrNonce.Int64(int64(nonce)))
}

func (*RequestTracer) SetSlotID(op *Operation, slotID uint32) {
	op.SetAttributes(AttrSlotID.Int(int(slotID)))
}

func (*RequestTracer) SetStateHash(op *Operation, stateHashHex string) {
	if stateHashHex == "" {
		return
	}
	op.SetAttributes(attribute.String("devshard.state_hash", stateHashHex))
}

func (*RequestTracer) SetDiffsCount(op *Operation, count int) {
	op.SetAttributes(attribute.Int("devshard.diffs_count", count))
}

func (*RequestTracer) SetSignaturesReturned(op *Operation, count int) {
	op.SetAttributes(attribute.Int("devshard.signatures_returned", count))
}

func (*RequestTracer) SetDiffsRange(op *Operation, from, to uint64) {
	op.SetAttributes(
		attribute.Int64("devshard.from", int64(from)),
		attribute.Int64("devshard.to", int64(to)),
	)
}

func (*RequestTracer) SetDiffsReturned(op *Operation, count int) {
	op.SetAttributes(attribute.Int("devshard.diffs_returned", count))
}

func (*RequestTracer) SetMempoolSize(op *Operation, count int) {
	op.SetAttributes(attribute.Int("devshard.mempool_size", count))
}

func (*RequestTracer) SetResponseContentLength(op *Operation, length int) {
	op.SetAttributes(attribute.Int("http.response_content_length", length))
}

func (*RequestTracer) SetGossipTxsBytes(op *Operation, length int) {
	op.SetAttributes(attribute.Int("devshard.txs_bytes", length))
}

func (*RequestTracer) SetGossipTxsCount(op *Operation, count int) {
	op.SetAttributes(attribute.Int("devshard.txs_count", count))
}

func (*RequestTracer) SetInferenceBodyBytes(op *Operation, length int) {
	op.SetAttributes(attribute.Int("http.body_bytes", length))
}

func (*RequestTracer) SetInferenceResponse(op *Operation, responseNonce uint64, executionExpected, cachedResponse bool) {
	op.SetAttributes(
		attribute.Int64("devshard.response_nonce", int64(responseNonce)),
		attribute.Bool("devshard.execution_expected", executionExpected),
		attribute.Bool("devshard.cached_response", cachedResponse),
	)
}

func modelMetric(model string) []attribute.KeyValue {
	if model == "" {
		return nil
	}
	return []attribute.KeyValue{attribute.String("model", model)}
}
