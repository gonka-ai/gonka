package observability

import (
	"context"
	"net/http"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestTracePropagation_W3CExtractInject(t *testing.T) {
	prev := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
		otel.SetTextMapPropagator(prevProp)
	})

	const incomingTraceID = "0af7651916cd43dd8448eb211c80319c"
	incomingHeader := http.Header{}
	incomingHeader.Set("traceparent",
		"00-"+incomingTraceID+"-b7ad6b7169203331-01")

	ctx := ExtractRequestContext(context.Background(), incomingHeader)

	tracer := Default.Request()
	ctx, op := tracer.StartRequest(ctx, http.MethodGet, "/v1/test")
	defer op.Finish(nil)

	gotTrace := op.span.SpanContext().TraceID().String()
	if gotTrace != incomingTraceID {
		t.Fatalf("inbound trace id not propagated to span: got %q want %q",
			gotTrace, incomingTraceID)
	}

	out := http.Header{}
	InjectRequestContext(ctx, out)
	tp2 := out.Get("traceparent")
	if tp2 == "" {
		t.Fatalf("InjectRequestContext did not set traceparent header")
	}
	if !containsTraceID(tp2, incomingTraceID) {
		t.Fatalf("outgoing traceparent %q does not carry trace id %q",
			tp2, incomingTraceID)
	}
}

func containsTraceID(traceparent, traceID string) bool {
	parts := splitDash(traceparent)
	return len(parts) >= 2 && parts[1] == traceID
}

func splitDash(s string) []string {
	out := []string{}
	cur := ""
	for _, r := range s {
		if r == '-' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
