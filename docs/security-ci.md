# Security checks in CI

`.github/workflows/security.yml` runs security scanners on pull requests, on
pushes to `main`, `upgrade-v*` and the devshard release branches
(`devshard/v*`, `devshard-0.2.x-*`), and on a schedule. This page explains what
each check looks for and what to do when it reports something.

## When checks run

| Trigger | What runs |
| --- | --- |
| Pull request to one of these branches | Checks for the areas the PR touches (see the table below) |
| Push to one of these branches | All per-change checks except golangci-lint |
| Nightly (02:17 UTC) | All per-change checks on `main` except gitleaks and golangci-lint, plus image scans |
| Weekly (Monday 03:43 UTC) | gitleaks over the full git history |
| Manual (`workflow_dispatch`) | Everything |

`docker-build.yml` also scans each image it pushes.

## Checks

| Job | Tool | Looks for | Runs on a PR when it changes |
| --- | --- | --- | --- |
| Secrets | gitleaks | Keys, tokens and passwords in the commits of the PR or push. For a new branch or a force push: every commit not yet on the default branch. The job fails if the pushed commits cannot be determined | always |
| Go (per module) | govulncheck | Known vulnerabilities in dependencies that the code actually calls | Go code, `go.mod`, `go.sum` of the module or of a module it depends on (`common`, `inference-chain`) |
| Go (per module) | gosec | Insecure Go patterns | same as govulncheck |
| Go lint, new findings | golangci-lint (`errcheck`, `staticcheck`, `ineffassign`) | Unhandled errors and bugs in code added by the PR | `inference-chain/` |
| Dependencies | osv-scanner | Known vulnerabilities in Python, Rust and npm lockfiles | a lockfile |
| SAST | Semgrep | Insecure patterns in Go, Python and Kotlin, plus project rules in `.semgrep/` | source code, compose files |
| Solidity | Slither | Smart-contract bugs in `BridgeContract.sol` | `proposals/ethereum-bridge-contact/` |
| Workflows | actionlint, zizmor | Broken and insecure GitHub Actions workflows | `.github/` |
| Dockerfiles and configs | hadolint, trivy config | Dockerfile and Kubernetes misconfiguration | a Dockerfile, `deploy/` |
| Image scan | trivy image | Critical/High CVEs with a fix available in built images | nightly only |

## Blocking and report-only

Each check has an `ENFORCE_*` switch at the top of `security.yml`.

* `"true"`: a finding fails the job.
* `"false"`: report-only. The job passes, adds a warning annotation to the
  run and writes the output to the job summary.

Only `gitleaks` on new commits is blocking today. Every other check is
report-only because the existing code already has findings. To make a check
blocking, fix or suppress its existing findings, then set its switch to
`"true"`.

Semgrep (on pull requests) and golangci-lint report only what the PR
introduces, so they can be switched to blocking without clearing a backlog.
On push and nightly runs Semgrep scans the whole tree and stays report-only
whatever `ENFORCE_SEMGREP` says.

## Project Semgrep rules

Rules in `.semgrep/` cover bug classes found in the security audit.

| File | Rule | Bug class |
| --- | --- | --- |
| `consensus-determinism.yml` | `gonka-consensus-math-rand` | Randomness the block proposer can bias, or that differs between validators |
| | `gonka-consensus-wall-clock` | `time.Now()` in state-machine code |
| | `gonka-consensus-goroutine` | Goroutines in state-machine code |
| | `gonka-consensus-map-iteration` | Iteration over a map (random order) |
| | `gonka-consensus-float` | Floating-point arithmetic |
| `unsafe-deserialization.yml` | `gonka-python-pickle-load` | Unpickling untrusted data |
| | `gonka-python-torch-load-unsafe` | `torch.load` without `weights_only=True` |
| `exposed-ports.yml` | `gonka-compose-port-all-interfaces` | Ports published on every host interface in `deploy/` |

The consensus rules apply to `inference-chain/x` and `inference-chain/app`
only, without queries (`query_*.go`) and client-side code. When an audit or an incident finds a new bug class, add one rule for it.

## Handling a finding

1. **Real problem: fix it.** For a leaked secret, removing it from the file is
   not enough: revoke the secret first, then remove it.
2. **Vulnerable dependency: update it.** If no fixed version exists, record
   the decision (see suppressions below) with a link to the advisory.
3. **False positive: suppress it at the narrowest scope** and say why in the
   same line or commit. A suppression without a reason is not accepted in
   review.

Do not report a suspected vulnerability in Gonka code in a public issue or PR.
Follow `SECURITY.md`.

### Suppressions

| Tool | How |
| --- | --- |
| gitleaks | Append `# gitleaks:allow` to the line, or add a path/regex to `.gitleaks.toml`. Use the config for whole classes of files (public keys, fixtures) |
| Semgrep | `// nosemgrep: <rule-id>` on the line, with a reason. Whole paths go to `.semgrepignore` |
| gosec | `// #nosec G<id> -- reason` on the line |
| golangci-lint | `//nolint:<linter> // reason` on the line |
| govulncheck | No inline suppression. Update the dependency; if the vulnerable function is reported as not called, the finding is informational |
| osv-scanner | `osv-scanner.toml` next to the lockfile, with `[[IgnoredVulns]]`, an `id`, an `ignoreUntil` date and a `reason` |
| hadolint | `# hadolint ignore=DL<id>` above the instruction |
| trivy | `.trivyignore` in the repository root (one ID per line, with a comment) |
| zizmor | `# zizmor: ignore[<audit>]` on the line |
| Slither | `// slither-disable-next-line <detector>` |

## Tool versions

* Binaries from GitHub releases (gitleaks, osv-scanner, actionlint, hadolint,
  trivy, golangci-lint) are pinned by version and SHA-256 in
  `.github/scripts/install-security-tool.sh`. To upgrade, change both values;
  take the checksum from the release's checksums file.
  The golangci-lint version is also set in `.github/workflows/dont_panic.yml`:
  change it there too.
* `govulncheck`, `gosec`, Semgrep, zizmor and Slither versions are set in the
  `env` block of `security.yml`.
* Actions used by the workflow are pinned to commit SHAs.

## Known gaps

* **Forked Cosmos SDK.** `go.mod` replaces `github.com/cosmos/cosmos-sdk` with
  `github.com/gonka-ai/cosmos-sdk`. Vulnerability databases index advisories
  by the upstream module path, so upstream advisories may not be reported for
  the fork. Watch the upstream Cosmos SDK and CometBFT security advisories.
* **Kotlin dependencies (`testermint`).** There is no Gradle lockfile, so
  osv-scanner has nothing to scan there. Add `gradle.lockfile`
  (`dependencyLocking`) to cover it; the workflow picks it up automatically.
* **Software built from source in images** (for example OpenSSL in the
  `mlnode` images) is not detected by image scanners.
* **`mlnode` images** are not built by the nightly image scan (GPU base
  images, large). Their Dockerfiles are covered by hadolint and trivy config,
  their Python dependencies by osv-scanner.
* Scanners find known patterns. They do not find protocol-logic bugs.
