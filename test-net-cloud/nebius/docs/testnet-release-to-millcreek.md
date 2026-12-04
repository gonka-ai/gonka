# Testnet releases to millcreek-rd/gonka-public

As of 2026-12-04

## Overview

Testnet chain releases (inferenced, decentralized-api, edge-api zips) are built by the fork's own Actions and published as releases on `millcreek-rd/gonka-public`. Mainnet releases from `gonka-ai/gonka` keep going to `product-science/race-releases` and are not affected.

The fork runs the same `publish_upgrade_binaries.yml` workflow as upstream, with one extra commit that points the release step at the fork itself. A tag push runs the workflow file from the tagged commit, so every release tag must sit on a commit that carries that patch.

Branches that carry the patch use the `testnet/` prefix. They exist only for testnet releases on the fork: never push them to `origin` (gonka-ai/gonka) and never tag mainnet releases from them.

Before you start, the fork must already have:

- Actions enabled, with the "Build and Release to race-releases" workflow on and workflow permissions set to read and write.
- Unwanted workflows disabled (for example `docker-build.yml`).
- A tag ruleset on `refs/tags/release/**` that restricts create, update and delete, with you on its bypass list.
- Immutable releases turned on.
- You with write (or admin) access to `millcreek-rd/gonka-public`.

## One-time: create the workflow patch commit

Do this once. The result is a branch with a single commit that you cherry-pick onto every release.

1. Add the fork as a remote:

```bash
cd gonka
git remote add millcreek git@github.com:millcreek-rd/gonka-public.git
git fetch millcreek
```

2. Create the patch branch from upstream `main`:

```bash
git fetch origin
git switch -c testnet/release-workflow-patch origin/main
```

3. Edit `.github/workflows/publish_upgrade_binaries.yml`:
    - Delete the whole step "Generate GitHub App Installation Token for release" (`id: get_release_token`). It needs gonka-ai's App secrets, which the fork does not have.
    - In the step "Create chain release in race-releases", change the token and repository so the fork publishes to itself:

```diff
-      - name: Create chain release in race-releases
+      - name: Create chain release in this repository
         if: ...
         uses: softprops/action-gh-release@v2
         with:
-          token: ${{ steps.get_release_token.outputs.token }}
-          repository: product-science/race-releases
+          token: ${{ github.token }}
+          repository: ${{ github.repository }}
```

The "Publish devshardd release" step already uses `${{ github.repository }}` and needs no change.

4. Commit the change:

```bash
git commit -am "Publish release zips to the millcreek fork itself instead of product-science/race-releases."
```

5. Push the patch branch to the fork so others can reuse it:

```bash
git push millcreek testnet/release-workflow-patch
```

## Per release: build and publish

The examples use `release/v0.2.17-testnet-7` cut from `upgrade-v0.2.17`. Replace the version and source branch with yours.

1. Branch from the gonka-ai commit you want to release:

```bash
git fetch origin millcreek
git switch -c testnet/v0.2.17-testnet-7 origin/upgrade-v0.2.17
# or from a specific commit:
# git switch -c testnet/v0.2.17-testnet-7 <sha>
```

2. Apply the workflow patch:

```bash
git cherry-pick testnet/release-workflow-patch
```

If upstream changed the workflow file, resolve the conflict so there is no `create-github-app-token` step and the release step uses `token: ${{ github.token }}` and `repository: ${{ github.repository }}`. Then refresh `testnet/release-workflow-patch` from that result so the next release cherry-picks cleanly.

3. Check the patch before tagging:

```bash
grep -n -E "race-releases|APP_ID|get_release_token|repository:" \
  .github/workflows/publish_upgrade_binaries.yml
# expect: no APP_ID / get_release_token lines
# expect: repository: ${{ github.repository }}
# race-releases may remain only in the workflow name and comments
```

4. Push the branch, then create and push the tag, both to `millcreek` only:

```bash
git push millcreek testnet/v0.2.17-testnet-7
git tag release/v0.2.17-testnet-7
git push millcreek release/v0.2.17-testnet-7
```

Never push this tag to `origin`. On gonka-ai it would run the unpatched workflow and publish to race-releases. The fork does not need to have the upstream branch: pushing your branch uploads every commit it needs.

## Verify the release

1. Watch the run:

```bash
gh run list -R millcreek-rd/gonka-public \
  --workflow publish_upgrade_binaries.yml -L 3
gh run watch -R millcreek-rd/gonka-public <run-id>
```

2. Check the release and its assets:

```bash
gh release view release/v0.2.17-testnet-7 -R millcreek-rd/gonka-public
# expect: inferenced-amd64.zip, decentralized-api-amd64.zip
# (+ the edge-api zip if it was built)
```

3. Record the checksums:

```bash
gh release download release/v0.2.17-testnet-7 \
  -R millcreek-rd/gonka-public -D ./rel-testnet-7
shasum -a 256 ./rel-testnet-7/*.zip
```

4. Point the testnet docs and the upgrade proposal at the new location. Downloads now come from:

```
https://github.com/millcreek-rd/gonka-public/releases/download/release/v0.2.17-testnet-7/<file>.zip
```

Update the binary URLs and sha256 values in the join guide and in the upgrade proposal's binaries map to match step 3.

## Troubleshooting

| Symptom | Cause | Fix |
| --- | --- | --- |
| Tag pushed, no workflow run | Actions are off in the fork, or "Build and Release to race-releases" is disabled | Enable Actions and that workflow, then push a new tag number |
| `Resource not accessible by integration` on the release step | Workflow permissions are read-only | Set workflow permissions to read and write (repo or org setting) |
| Run fails at "Generate GitHub App Installation Token" | The tagged commit has no workflow patch | Cherry-pick the patch, tag the next number |
| Tag push rejected | You are not on the tag ruleset's bypass list | Ask a fork admin to add you |
| Build is wrong after publishing | Releases are immutable | Fix the branch and tag the next number (`-8`); never move a published tag |
