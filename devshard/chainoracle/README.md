# chainoracle

Where devshard processes get block headers and chain parameters from, plus the HTTP surface and the mock chain used in tests.

| Package | Purpose | Rules to read before changing it |
| --- | --- | --- |
| `blocks/failover`, `blocks/tipcache`, `blocks/direct` | the header sources hosts and the gateway use | [failover](../docs/chainoracle.md#failover), [tip cache](../docs/chainoracle.md#tip-cache) |
| `blocks/client`, `server` | the HTTP wire protocol | [HTTP client and server](../docs/chainoracle.md#http-client-and-server) |
| `blocks/verifier` | header integrity | [verification](../docs/chainoracle.md#verification) |
| `blocks/observer`, `blocks/standalone` | mock chain for tests | [mock chain](../docs/chainoracle.md#mock-chain) |
| `params` | NodeManager stand-in for testenv | [chain parameters](../docs/chainoracle.md#chain-parameters) |
| `blocks/headertime` | height to header time, timeout decisions | [header-time map](../docs/header-time-map.md) |
