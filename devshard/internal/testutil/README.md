# testutil

Fixtures shared by devshard tests. Helpers that would create an import cycle with the state machine live in `internal/statetest`.

## Protocol version

Test sessions bind the same tag everywhere: the pinned fixture version when one is set, otherwise the effective default. A machine applies under the pin, so a store that recorded another tag would be replayed under different rules and the roots would diverge. The test route prefix carries the same tag, because user sessions take the version from the route. Fixtures that are not about the empty-floor rule stay on the version that still accepts an unstamped first start; a version passed explicitly wins.

## Fixture values

The test prompt is exactly 100 bytes and declares the test token reservation, so it passes the host's workload checks with the default start values. The seal grace used by tests is tiny, so that seal scenarios never wait on the production default.

`TestResponseHash` and `TestServedHash` are SHA-256 digests because apply rejects any other length on a finish. In `internal/statetest`, the floor observation must carry `TimeMs`, or `TimeoutDue` never arms for a row with no header-map entry.
