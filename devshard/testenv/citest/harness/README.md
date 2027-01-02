# citest harness

Docker helpers for the stack scenarios in [citest](../), described in [scenarios](../../docs/scenarios.md). A stack is a generated compose workdir under `testenv/` with random localhost ports, removed on cleanup.

Read [the harness constraints](../../../docs/testenv.md#docker-harness-citestharness) before changing stack start order, compose patching or a wait.
