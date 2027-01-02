package observability

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

const (
	GatewayServiceName = "gateway"

	gatewayTracer      = tracerID("gateway")
	gatewayRequestSpan = spanID("gateway.request")
)

func StartGatewayRequest(ctx context.Context) (context.Context, trace.Span) {
	return otel.Tracer(string(gatewayTracer)).Start(
		ctx,
		string(gatewayRequestSpan),
		trace.WithSpanKind(trace.SpanKindServer),
	)
}
