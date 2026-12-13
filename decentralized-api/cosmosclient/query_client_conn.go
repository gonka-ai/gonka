package cosmosclient

import (
	"context"
	"decentralized-api/observability"
	"fmt"
	"strings"

	"go.opentelemetry.io/otel"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type observedQueryClientConn struct {
	inner grpc.ClientConnInterface
}

// newObservedQueryClientConn wraps a client.Context (RPC abci_query) or a
// direct chain gRPC connection.
func newObservedQueryClientConn(conn grpc.ClientConnInterface) observedQueryClientConn {
	return observedQueryClientConn{inner: conn}
}

func (c observedQueryClientConn) Invoke(ctx context.Context, method string, args interface{}, reply interface{}, opts ...grpc.CallOption) error {
	service, rpcMethod := splitGRPCMethod(method)
	queryCtx, queryOp := observability.Chain.StartGRPCQuery(ctx, service, rpcMethod)
	var (
		err     error
		spanErr error
	)
	defer func() {
		// status.Code does not unwrap, so derive it from the original gRPC
		// error before we wrap it for tracing context.
		observability.Chain.SetRPCStatus(queryOp, status.Code(err).String())
		queryOp.FinishErr(&spanErr)
	}()
	queryCtx = injectGRPCTraceContext(queryCtx)
	err = c.inner.Invoke(queryCtx, method, args, reply, opts...)
	if err != nil {
		spanErr = fmt.Errorf("grpc query: service=%s, method=%s: %w", service, rpcMethod, err)
	}
	return err
}

func (c observedQueryClientConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return c.inner.NewStream(ctx, desc, method, opts...)
}

// latestHeightNotReady is what a node's gRPC server answers for latest-height
// queries until it commits its first block after start; ABCI answers them.
const latestHeightNotReady = "context did not contain latest block height"

// grpcQueryConn sends queries over chain gRPC and repeats over RPC the ones a
// freshly started node cannot serve on gRPC yet.
type grpcQueryConn struct {
	grpc grpc.ClientConnInterface
	rpc  grpc.ClientConnInterface
}

func (c grpcQueryConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	err := c.grpc.Invoke(ctx, method, args, reply, opts...)
	if err != nil && strings.Contains(err.Error(), latestHeightNotReady) {
		return c.rpc.Invoke(ctx, method, args, reply, opts...)
	}
	return err
}

func (c grpcQueryConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return c.grpc.NewStream(ctx, desc, method, opts...)
}

func splitGRPCMethod(fullMethod string) (string, string) {
	trimmed := strings.TrimPrefix(fullMethod, "/")
	if trimmed == "" {
		return "unknown", "unknown"
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 {
		return trimmed, "unknown"
	}
	return parts[0], parts[1]
}

type grpcMetadataCarrier struct {
	metadata.MD
}

func (c grpcMetadataCarrier) Get(key string) string {
	values := c.MD.Get(key)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func (c grpcMetadataCarrier) Set(key string, value string) {
	c.MD.Set(key, value)
}

func (c grpcMetadataCarrier) Keys() []string {
	keys := make([]string, 0, len(c.MD))
	for key := range c.MD {
		keys = append(keys, key)
	}
	return keys
}

func injectGRPCTraceContext(ctx context.Context) context.Context {
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		md = metadata.New(nil)
	} else {
		md = md.Copy()
	}
	otel.GetTextMapPropagator().Inject(ctx, grpcMetadataCarrier{MD: md})
	return metadata.NewOutgoingContext(ctx, md)
}
