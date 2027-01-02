# `gatewayprotocol` — protocol rules a host, a verifier or the chain judge

The gateway `devshard/cmd/gateway` talks to hosts and to the chain. A rule lives in this tree when a host, a verifier or the chain would reject, pay differently or judge differently if it received a result built another way. Everything else is gateway-local and stays in its gateway: locking, memory ownership, panic recovery, HTTP, logging, metrics, and choices no other party can tell apart, such as a byte layout the chain decodes to the same message.

A protocol change is made here, once. The rules and their edge cases are in [the gateway protocol library](../docs/gateway-protocol-library.md); each package's README says what it owns. A gateway change that needs a rule to behave differently changes the rule here or argues that it is local and moves it out.

## Layers

| Package | Owns | May import |
| --- | --- | --- |
| [`chatframe`](./chatframe/README.md) | the join and sign-every schedule a host applies to a chat stream | `devshard/host`, `devshard/types` |
| [`probe`](./probe/README.md) | the token budget of a probe: its reservation and its declared input length | `devshard/state`, `devshard/user`, standard library |
| [`settlement`](./settlement/README.md) | the settle message, the slot order of its lists, the signatures it posts, the settlement root | `devshard/state`, `devshard/types`, standard library |
| [`settlementwire`](./settlementwire/README.md) | the mapping from the settle message to `MsgSettleDevshardEscrow` and its marshalling | `settlement`, `github.com/productscience/inference/x/inference/types`, `google.golang.org/protobuf/encoding/protowire`, standard library |
| [`streamevidence`](./streamevidence/README.md) | which lines of an error stream are evidence, the `[DONE]` test, the error-miss payload they serialize into, and whether that payload proves the error | `common/completionapi`, standard library |
| [`timeoutclaim`](./timeoutclaim/README.md) | the choice between an error-miss claim and a timeout vote, the Finish a claim carries, and the timeout vote's payload | `devshard/host`, `devshard/types` |

Forbidden in every package of the tree: `devshard/cmd/...`, `sync`, `sync/atomic`, `net/http`, `os`, `log`, `log/slog`, `devshard/logging`, `devshard/observability`, `github.com/prometheus/...`. The tree holds rules, not runtime: state, transport and observability belong to the gateway that calls it.

## Boundary

Only `devshard/cmd/gateway/...` and the tree itself may import it, and `guard_test.go` enforces both that and the layer table. See [boundary](../docs/gateway-protocol-library.md#boundary).
