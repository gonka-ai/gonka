<!-- Feature pull request template. For a bug fix use bugfix.md, for anything else the default template. Each comment shows the shape of a good section; replace the comment with your text. A section that does not apply is deleted, never filled with "N/A" or left empty. The examples are illustrative: the names in them are not real. -->

## Summary

<!-- What the feature does and who needs it, in two or three sentences.
Example: A host can mark itself draining so the gateway stops sending it new sessions while running ones finish. Operators need this to restart a host without failed requests. -->

## Linked issue

<!-- One issue reference per line, nothing else. Open the issue first when none exists. Write `Refs #<n>`; write `Closes #<n>` only for a pull request into main whose change needs no release, because GitHub closes the issue on merge.
Example:
Refs #123 -->

## Design

<!-- The approach in a few lines, the alternative you rejected and why, and links: the proposal discussion for a protocol or architecture change, and the spec or doc under proposals/ or a docs/ folder that you wrote or changed.
Example: A new `draining` flag on the host status record, read by the scheduler. Rejected: removing the host from the group, because it needs a chain transaction. Spec: devshard/docs/host-health.md. -->

## What changed

<!-- One bullet per component touched: what changed there and why.
Example:
- `devshard/host`: add the `draining` status and refuse new sessions while it is set.
- `devshard/docs/host-health.md`: document the status. -->

## How it was tested

<!-- The exact commands, from which directory, and the result line each printed. Name the tests you added and the behaviour each proves. Say what you did not run and why.
Example:
- `cd devshard && go test -race ./host/...`: `ok devshard/host 3.4s`; `TestDrainingHostRefusesNewSession` covers the refusal.
- Not run: `make e2e` (needs Docker). -->

## Compatibility and upgrade impact

<!-- Consensus state, store layout, parameters, protobuf messages, signed bytes, ML node endpoints, wire formats: what changes and how a live network gets it (upgrade handler, migration, parameter default set by the handler, dual-version rollout). For devshard: which protocol checks the change reaches. A devshard change must not branch on an older devshard major version.
Example: The status is host-local and never signed. Old and new builds of the same version interoperate because the field is ignored by the old build. -->

## Rollout

<!-- New environment variables, settings, metrics and log lines with the place they are documented, the default, how to turn the feature off, and the order in which components must be upgraded.
Example: New `DEVSHARD_HOST_DRAINING_ENABLED`, off by default, documented in devshard/docs/host-health.md. Hosts first, gateway after. -->

## Risks

<!-- What could go wrong in production, what the feature does not cover, follow-ups, and the measurement behind any performance parameter you chose.
Example: A host left draining forever looks healthy to monitoring. Follow-up: an alert on drain age. -->

## QA after merge

<!-- Every pull request keeps this section. Tick one box and write after the colon. QA needed: what to check, on which environment, and the expected result. QA not needed: the reason; after the merge, set the status "PR is merged, QA not needed" in the upgrade project. QA is tracked on this pull request in the upgrade project, not in a separate issue.
Example:
- [x] QA needed: on testnet, restart one host between two snapshots; its sessions keep voting and the host log shows no nonce mismatch. -->

- [ ] QA needed:
- [ ] QA not needed:

## Checklist

- [ ] Build, vet, lint and tests of every changed module pass; commands and results are above
- [ ] `gofmt -l` prints nothing for the changed Go files
- [ ] New tests fail when the code is wrong and use no real sleep, timer or network
- [ ] Docs are updated next to their neighbours for every new setting, variable or behaviour
- [ ] The diff was read in full: no stray files, debug output or commented-out code
