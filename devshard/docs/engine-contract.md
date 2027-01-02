# Engine and host contracts

The interfaces and shared helpers at the root of the devshard module: what a host expects from the inference and validation engines, how validation leases are reported, and the route and encoding rules every component shares.

## Execution and recovery

An execution request carries the escrow, its epoch, the prompt and an optional writer that receives the raw node response as it streams. The response-leg height stamp already attached to the hop, when present, is used for the finish instead of a later oracle read; a higher session height floor still overrides it.

The host tells the engine whether an earlier execution may have stored a response and lost its finish:

- run the model without reading payload storage (the default);
- rebuild from a stored response, and run the model only when none exists, because storage keeps the first response and a second run would commit a hash validators never see, so a failed storage read fails the execution;
- rebuild from a stored response or fail, never running the model.

## Validation engine

A validation returns its verdict with a short reason tag and key-value details, which are logged so an invalid vote is never opaque. Two outcomes are not votes: "skipped" means the attempt was deliberately abandoned (typically the executor no longer has the payload) and is a quiet no-op; "deferred" means local credits are exhausted, the obligation stays retryable and no lease is marked skipped. An engine may offer a scheduling hint saying whether it has credit for a model; the validation call still reserves the credit itself.

An engine that records completions must be asked before a validation is submitted. "Lease abandoned" means do not submit or mark it submitted; it covers a lease that was stolen or completed and one this instance held past its time-to-live, and in the latter case the caller should also back off. Releasing a lease this instance does not remember acquiring does nothing.

## Lease conflicts

A refused acquire means only that some row was in the way: this instance's own residue from before a restart, a sibling's row, or a completed row kept to block a duplicate submit. The conflict report describes the row, but is read after the failed acquire and may be out of date. A skipped status holds the inference back; the other fields are diagnostic. It records whether the row was already gone, in which case a retry need not wait out the cooldown. Ownership is the participant address plus the process instance identifier; the hostname is not consulted and an empty identifier matches nothing. The lease rules themselves are in [storage.md](./storage.md#validation-leases).

## Chain limits and availability

The maximum nonce comes from the chain's escrow parameters and is read on each new diff, to enforce it and to reserve headroom for finalization. The host hot path reads availability from a process-local snapshot (`AvailabilityTracker` in `availability.go`), and a host without one treats devshard as enabled.

`AvailabilityTracker` is a process-local snapshot read on the host's hot path. Standalone `devshardd` is meant to receive this state from a devshard-owned mainnet params provider, not from dapi-specific wiring.

## Routes

The protocol is mounted at `/devshard/{version}`; that is the only accepted shape of a route prefix. Public observability is also mounted without a version. The router catalog health check is a catalog admission, not a host inference request. Connect procedures live under the session's `rpc` path below the versioned prefix.

## JSON

Canonical JSON (sorted keys, no HTML escaping) is what components hash, so they agree. Numeric request fields are accepted as numbers or, for floating-point values, as strings, because some clients send them that way.
