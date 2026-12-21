<!-- Default pull request template. For a new feature use .github/PULL_REQUEST_TEMPLATE/feature.md, for a bug fix use .github/PULL_REQUEST_TEMPLATE/bugfix.md. Each comment shows the shape of a good section; replace the comment with your text. A section that does not apply is deleted, never filled with "N/A" or left empty. The examples are illustrative: the names in them are not real. -->

## Summary

<!-- What changes and the problem it solves, in two or three sentences, and how you know the problem is real.
Example: Host sessions stop accepting new nonces when the escrow has less balance than one nonce fee, and the user gets a generic 500. The session now returns a typed insufficient-escrow error before the nonce is committed. Seen in the host logs of the issue below. -->

## Linked issue

<!-- One issue reference per line, nothing else. Open the issue first when none exists. Write `Refs #<n>`; write `Closes #<n>` only for a pull request into main whose change needs no release, because GitHub closes the issue on merge.
Example:
Refs #123 -->

## What changed

<!-- One bullet per component touched: what changed there and why. A reviewer maps every changed file to a bullet.
Example:
- `devshard/user`: return `ErrInsufficientEscrow` before committing a nonce.
- `devshard/docs/inference-lifecycle.md`: document the new error. -->

## How it was tested

<!-- The exact commands, from which directory, and the result line each printed. Name the tests you added. Say what you did not run (Docker, testermint, GPU, e2e) and why.
Example:
- `cd devshard && go test -race ./user/...`: `ok devshard/user 2.1s`.
- Not run: `make e2e` (needs Docker). -->

## Compatibility and upgrade impact

<!-- Does the change alter consensus state, a store layout, a parameter, a protobuf message, signed bytes, an ML node endpoint or a wire format? If so: the upgrade handler or migration, the parameter default and how the live chain gets it, and how old and new builds coexist.
Example: No change to signed bytes: the error is raised before any message is built. Hosts of one group keep agreeing on state roots. -->

## Risks

<!-- What could go wrong in production, what the change does not cover, follow-ups, and the measurement behind any performance parameter you chose.
Example: Clients that matched on the old 500 text now see a different error. No known caller does. -->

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
