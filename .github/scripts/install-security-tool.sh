#!/usr/bin/env bash
# Install a pinned security scanner on a GitHub-hosted linux/amd64 runner.
#
# Every binary is downloaded from its GitHub release and verified against the
# SHA-256 recorded below before it is installed. To upgrade a tool, change the
# version and the checksum together (take the checksum from the release's
# checksums file).
#
# Usage: install-security-tool.sh <tool> [<tool> ...]
set -euo pipefail

GITLEAKS_VERSION=8.30.1
GITLEAKS_SHA256=551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb

OSV_SCANNER_VERSION=2.7.1
OSV_SCANNER_SHA256=fb7dab19a8bd9bbe5c3189f09d4b7ee1820c9553a23bac202648a56efd2f6ee8

ACTIONLINT_VERSION=1.7.12
ACTIONLINT_SHA256=8aca8db96f1b94770f1b0d72b6dddcb1ebb8123cb3712530b08cc387b349a3d8

HADOLINT_VERSION=2.15.1
HADOLINT_SHA256=c7187db94eeeeca956519a6af171adc31453941a1e777961f6e680f697c8c507

TRIVY_VERSION=0.76.2
TRIVY_SHA256=bc0fc726e017b8927a62b2d3531d7a84ee01769daf5c99ed866dced54089fdbf

# Keep the version the same as in .github/workflows/dont_panic.yml.
GOLANGCI_LINT_VERSION=2.16.0
GOLANGCI_LINT_SHA256=9bb2f6f4a1d527a30f4dbf185efcb6435e86578f3bef62eb0a476467ca15e758

BIN_DIR="${SECURITY_TOOLS_BIN:-${RUNNER_TEMP:-/tmp}/security-tools/bin}"
mkdir -p "$BIN_DIR"

# fetch <url> <sha256> <output file>
fetch() {
  curl --fail --silent --show-error --location --retry 3 --output "$3" "$1"
  echo "$2  $3" | sha256sum --check --quiet
}

install_tool() {
  local tmp
  tmp="$(mktemp -d)"
  case "$1" in
    gitleaks)
      fetch "https://github.com/gitleaks/gitleaks/releases/download/v${GITLEAKS_VERSION}/gitleaks_${GITLEAKS_VERSION}_linux_x64.tar.gz" \
        "$GITLEAKS_SHA256" "$tmp/a.tar.gz"
      tar -xzf "$tmp/a.tar.gz" -C "$tmp" gitleaks
      install -m 0755 "$tmp/gitleaks" "$BIN_DIR/gitleaks"
      ;;
    osv-scanner)
      fetch "https://github.com/google/osv-scanner/releases/download/v${OSV_SCANNER_VERSION}/osv-scanner_linux_amd64" \
        "$OSV_SCANNER_SHA256" "$tmp/osv-scanner"
      install -m 0755 "$tmp/osv-scanner" "$BIN_DIR/osv-scanner"
      ;;
    actionlint)
      fetch "https://github.com/rhysd/actionlint/releases/download/v${ACTIONLINT_VERSION}/actionlint_${ACTIONLINT_VERSION}_linux_amd64.tar.gz" \
        "$ACTIONLINT_SHA256" "$tmp/a.tar.gz"
      tar -xzf "$tmp/a.tar.gz" -C "$tmp" actionlint
      install -m 0755 "$tmp/actionlint" "$BIN_DIR/actionlint"
      ;;
    hadolint)
      fetch "https://github.com/hadolint/hadolint/releases/download/v${HADOLINT_VERSION}/hadolint-linux-x86_64" \
        "$HADOLINT_SHA256" "$tmp/hadolint"
      install -m 0755 "$tmp/hadolint" "$BIN_DIR/hadolint"
      ;;
    trivy)
      fetch "https://github.com/aquasecurity/trivy/releases/download/v${TRIVY_VERSION}/trivy_${TRIVY_VERSION}_Linux-64bit.tar.gz" \
        "$TRIVY_SHA256" "$tmp/a.tar.gz"
      tar -xzf "$tmp/a.tar.gz" -C "$tmp" trivy
      install -m 0755 "$tmp/trivy" "$BIN_DIR/trivy"
      ;;
    golangci-lint)
      fetch "https://github.com/golangci/golangci-lint/releases/download/v${GOLANGCI_LINT_VERSION}/golangci-lint-${GOLANGCI_LINT_VERSION}-linux-amd64.tar.gz" \
        "$GOLANGCI_LINT_SHA256" "$tmp/a.tar.gz"
      tar -xzf "$tmp/a.tar.gz" -C "$tmp" --strip-components=1 \
        "golangci-lint-${GOLANGCI_LINT_VERSION}-linux-amd64/golangci-lint"
      install -m 0755 "$tmp/golangci-lint" "$BIN_DIR/golangci-lint"
      ;;
    *)
      echo "unknown tool: $1" >&2
      exit 2
      ;;
  esac
  rm -rf "$tmp"
  echo "installed $1 -> $BIN_DIR/$1"
}

if [ "$#" -eq 0 ]; then
  echo "usage: $0 <tool> [<tool> ...]" >&2
  exit 2
fi

for tool in "$@"; do
  install_tool "$tool"
done

if [ -n "${GITHUB_PATH:-}" ]; then
  echo "$BIN_DIR" >> "$GITHUB_PATH"
fi
