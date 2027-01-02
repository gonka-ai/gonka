# observability

Tracing, Prometheus metrics and structured logging for the devshard host (`devshardd`) and the parts of the gateway path that share them. It is a small typed facade, mirroring dapi's, so call sites do not use OpenTelemetry or Prometheus directly.

## Tracing and propagation

`devshardd` runs many instances behind `versiond`, so its OpenTelemetry surface is traces only; metrics are scraped from `/metrics`, which avoids metric churn when versions roll over. The W3C trace-context propagator is installed even when export is disabled, so trace ids still flow through, and a failing exporter degrades in process.

Outbound peer requests carry `traceparent` and `X-Request-Id`; `X-Inference-Id` is added only when the context holds an inference id. A valid inbound `X-Request-Id` wins over one already on the context, so gateway and host log one request id; an invalid or missing one falls back to the context id or a new one, and the bound id is echoed on the response.

`RequestIDMiddleware` is installed after `EchoMiddleware` (`server/routes.go`), so the span context is already extracted when the request id is bound.

## Metrics

Instruments live on a private registry and are registered lazily, so the metrics handler is safe before `Init`. Go runtime and process collectors are opt-in and only for the standalone binary: merged with another process's default registry they would duplicate metric families and break the scrape. `Init` registers the host lifecycle series eagerly only for the `devshardd` service; elsewhere they are registered on the first helper call.

- Per-escrow gauge series are deleted when a session settles or is evicted.
- The fattest-session memory series is replaced, so an old escrow id does not linger.
- An owed-validation gauge that grows for the whole escrow lifetime indicates a leak in the owed set.
- An executor-fault verdict is counted apart from `validationTotal`, so it is not counted as both an error and a success.
- A lease already held is counted as `leased`, not as an error.
- The per-peer session-state gauge is cleared when a peer's last connection closes; per-peer counters remain.
- `SetPeerSessionState` keeps exactly one of the `unauthenticated`, `attaching` and `ready` series of a peer at 1. The child's Attach counter carries no peer address label, to keep cardinality bounded.

## Log vocabulary

Lifecycle logs name a stage, a `Where` and a `Reason` from the constants in `ctx.go`; the `Fail...` helpers and the specialised `Log...` helpers count the matching lifecycle counter and log in one call; plain `Log` only logs. Fire-and-forget validation paths log and count the orphan instead of returning an error. Metric names and reason strings are a contract with dashboards and log queries.

`FailNoReceipt` returns its `httpErr` unchanged, so Echo's default error handler still derives the status code. `truncateBytes` cuts on a rune boundary by backing up at most a few bytes; validating the whole prefix instead is quadratic in the limit.

## Enforced by tests

- Every `Reason*` and `Where*` constant must be referenced outside its declaration somewhere under `devshard/`. The scan counts words in raw file text, so a name mentioned only in a comment also counts as used.
- Every metric named by a Grafana dashboard under `deploy/join/observability/grafana/dashboards/` whose file name contains `devshard` must be registered here.
