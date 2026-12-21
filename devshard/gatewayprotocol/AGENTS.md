# Agent guidelines for gatewayprotocol

`devshard/gatewayprotocol` holds the protocol rules the gateway shares with the hosts and the chain: settlement, timeout claims, stream evidence and probes, whatever a host, a verifier or the chain would reject, pay or judge differently if built another way. It lives on the devshard release branches beside `devshard/cmd/gateway`, which calls it. Rules use MUST, SHOULD and MAY as RFC 2119 defines them; `(CI)` names the workflow that checks a rule.

Both rule sets apply here. The devshard rules in [`../AGENTS.md`](../AGENTS.md) apply, its "Protocol checks" in full, because hosts and the chain judge what this package builds. The gateway rules in [`../cmd/gateway/AGENTS.md`](../cmd/gateway/AGENTS.md) apply too, its "Boundaries" and "Code" (comments included). The package's `README.md` holds the layer table, the forbidden imports and who may import the tree.

- A rule that no other party can tell apart (locking, HTTP, logging, metrics, runtime state) belongs in `cmd/gateway`, not here.
- Hosts MUST NOT link the tree, directly or through a gateway package: from `devshard/`, `go list -deps ./cmd/devshardd ./cmd/devshard-host | grep gatewayprotocol` MUST print nothing. `guard_test.go` does not see the indirect path.
- Run `go test -race ./gatewayprotocol/...` from `devshard/` beside the touched packages.
