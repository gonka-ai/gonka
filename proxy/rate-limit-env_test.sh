#!/usr/bin/env bash
# Test flow:
# 1. Take the Gonka API rate limit block out of entrypoint.sh.
# 2. Run it with each combination of GONKA_API_RATE_LIMIT_RPM and the old name GONKA_API_RATE_LIMIT_RPS.
# 3. Check the resulting limit, and that a warning is printed exactly when the old name is set.

set -euo pipefail

ROOT=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)

fail() {
  echo "rate-limit-env_test: $*" >&2
  exit 1
}

BLOCK=$(sed -n '/^# Gonka API (Standard/,/^# Dedicated budget/p' "$ROOT/entrypoint.sh")
case "$BLOCK" in
  *GONKA_API_RATE_LIMIT_VAL=*) ;;
  *) fail "rate limit block not found in entrypoint.sh" ;;
esac

check() {
  local expected_limit=$1 expected_warnings=$2 output limit warnings
  shift 2
  output=$(env -i PATH="$PATH" "$@" sh -c "$BLOCK"$'\n''echo "limit=$GONKA_API_RATE_LIMIT_VAL"' 2>&1)
  limit=$(sed -n 's/^limit=//p' <<<"$output")
  warnings=$(grep -c 'WARNING: GONKA_API_RATE_LIMIT_RPS' <<<"$output" || true)
  [ "$limit" = "$expected_limit" ] || fail "[$*] limit = $limit, want $expected_limit"
  [ "$warnings" = "$expected_warnings" ] || fail "[$*] warnings = $warnings, want $expected_warnings"
}

check 10 0
check 30 0 GONKA_API_RATE_LIMIT_RPM=30
check 50 1 GONKA_API_RATE_LIMIT_RPS=50
check 30 1 GONKA_API_RATE_LIMIT_RPM=30 GONKA_API_RATE_LIMIT_RPS=50

echo "rate-limit-env_test: ok"
