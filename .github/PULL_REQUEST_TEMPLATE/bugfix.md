<!-- Bug fix pull request template. For a new feature use feature.md, for anything else the default template. Each comment shows the shape of a good section; replace the comment with your text. A section that does not apply is deleted, never filled with "N/A" or left empty. The examples are illustrative: the names in them are not real. -->

## Summary

<!-- The symptom and the fix, in two or three sentences.
Example: A restarted host reloads a session with a stale nonce counter and rejects the next diff. The counter is now restored from the stored state before the host serves the session. -->

## Linked issue

<!-- One issue reference per line, nothing else. Open the issue first when none exists. Write `Refs #<n>`; write `Closes #<n>` only for a pull request into main whose change needs no release, because GitHub closes the issue on merge.
Example:
Refs #123 -->

## Root cause

<!-- The line or rule that is wrong and why it is wrong, in terms of the code, not of the symptom.
Example: `loadSession` rebuilds the state from the snapshot but skips the diffs after it, so the counter lags the stored state by the number of unsnapshotted diffs. -->

## Production trigger

<!-- The conditions under which it happens on a live network: which component, which sequence, how often, who is affected.
Example: Any host restart between two snapshots. Affects the restarted host only; its sessions miss votes until the next snapshot. -->

## What changed

<!-- One bullet per component touched: what changed there and why.
Example:
- `devshard/storage`: replay the diffs after the snapshot in `loadSession`. -->

## Regression test

<!-- The test that fails on the old code and passes on the fix: its name, the command, the failure you saw without the fix and the passing line with it.
Example:
- `TestLoadSessionReplaysDiffsAfterSnapshot` in `devshard/storage`.
- Without the fix: `nonce = 3, want 7`. With it: `ok devshard/storage 1.2s`. -->

## How it was tested

<!-- The other commands you ran, from which directory, and the result line each printed. Say what you did not run and why.
Example:
- `cd devshard && go test -race ./storage/...`: `ok devshard/storage 4.0s`.
- Not run: `make e2e` (needs Docker). -->

## Compatibility and upgrade impact

<!-- Does the fix change consensus state, stored data, signed bytes or a wire format, and how do already-corrupted instances recover? A state-breaking fix ships in an upgrade handler.
Example: No change to signed bytes or storage layout. A host that already served a stale counter recovers on the next restart. -->

## Risks

<!-- What could go wrong in production, what the fix does not cover, follow-ups.
Example: Replay adds startup time proportional to the diffs since the last snapshot; measured at 40 ms for 1000 diffs. -->

## QA after merge

<!-- Every pull request keeps this section. Tick one box and write after the colon. QA needed: what to check, on which environment, and the expected result. QA not needed: the reason; after the merge, set the status "PR is merged, QA not needed" in the upgrade project. QA is tracked on this pull request in the upgrade project, not in a separate issue.
Example:
- [x] QA needed: on testnet, restart one host between two snapshots; its sessions keep voting and the host log shows no nonce mismatch. -->

- [ ] QA needed:
- [ ] QA not needed:

## Checklist

- [ ] The regression test fails on the old code and passes on the fix
- [ ] Build, vet, lint and tests of every changed module pass; commands and results are above
- [ ] `gofmt -l` prints nothing for the changed Go files
- [ ] New tests fail when the code is wrong and use no real sleep, timer or network
- [ ] Docs are updated next to their neighbours for every new setting, variable or behaviour
- [ ] The diff was read in full: no stray files, debug output or commented-out code
