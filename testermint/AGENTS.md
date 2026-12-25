# Agent guidelines for testermint

The repository-wide rules in [`../AGENTS.md`](../AGENTS.md) apply; this file adds testermint's own. Rules use MUST, SHOULD and MAY as RFC 2119 defines them.

## What testermint is

Testermint is the integration test suite: Kotlin tests on JUnit 5 that start a local chain, API nodes and mock ML nodes in Docker (`initCluster`) and drive them through epochs, PoC, inference, governance and upgrades. [`README.md`](./README.md) explains the cluster model and the helpers. It is the only suite in which the chain and the API node run together, so a change that other components observe is proven here.

## Build and test

Testermint needs Docker and images built from the current tree. Run the make targets from the repository root.

```sh
make build-docker                       # images for the chain, API node, mock server, proxy, versiond and the rest
make run-tests TESTS=<TestClassName>    # one class; TESTS=ALL runs the whole suite
make run-sanity TESTS=<pattern>        # rebuilds the images, then runs the @Tag("sanity") tests that match the pattern
make build-for-upgrade-tests            # before an upgrade test
```

- You MUST run the classes your change affects and paste the result lines into the PR. The full suite runs in CI through `integration.yml` on pushes to `main` and `upgrade-v*` branches, or on a pull request when a maintainer comments `/run-integration`.
- `make run-tests` passes `-DexcludeTags=unstable,exclude`, so `@Tag("unstable")` and `@Tag("exclude")` keep a test out of the default run. Adding either tag to a test that your change makes fail is weakening a test and MUST NOT be done.
- Test logs are written to `logs/`; known recurring failures and their causes, such as an upgrade test running against an old build, are in `mcp_log_examiner/src/main/resources/guides/known_failures.md`.

## Rules and pitfalls

- A test MUST wait on the chain, not on the clock: use `waitForNextBlock()`, `waitForStage(...)` and the other block and epoch helpers instead of `Thread.sleep` or `delay`. Epochs are short in tests, so a fixed sleep races the epoch. Existing tests that sleep are not a model.
- A test SHOULD assert the end state the feature promises (balances, weights, statuses, events read back from the chain), not only that a transaction was accepted.
- A test that changes cluster state other tests depend on MUST call `markNeedsReboot()` so the next `initCluster` rebuilds the cluster.
- A new chain parameter MUST also appear in `src/main/kotlin/data/AppExport.kt`; the governance tests fail otherwise.
