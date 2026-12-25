#!/usr/bin/env bash
# Usage: agent-standard-check.sh BASE
# Lists the .go files changed between BASE and HEAD that gofmt would reformat and exits 1 if there are any.
set -euo pipefail

base=${1:?usage: agent-standard-check.sh BASE}

unformatted=$(git diff --name-only --diff-filter=ACMR -z "$base"...HEAD -- '*.go' | xargs -0 -r gofmt -l)
if [ -n "$unformatted" ]; then
  echo "gofmt would change these files:"
  echo "$unformatted"
  exit 1
fi
