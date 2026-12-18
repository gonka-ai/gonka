#!/usr/bin/env bash
# Turn a scanner's exit code into a job result.
#
# Usage: security-report.sh <check name> <exit code> <enforce: true|false> [<output file>]
#
# - exit code 0: check passed.
# - non-zero, enforce=true: fail the step.
# - non-zero, enforce=false: report-only. The step passes, a warning annotation
#   is added to the run and the output goes to the job summary.
set -euo pipefail

name="$1"
rc="$2"
enforce="$3"
output="${4:-}"

summary="${GITHUB_STEP_SUMMARY:-/dev/null}"

if [ "$rc" -eq 0 ]; then
  echo "### ✅ ${name}: no findings" >> "$summary"
  exit 0
fi

{
  if [ "$enforce" = "true" ]; then
    echo "### ❌ ${name}: findings (blocking)"
  else
    echo "### ⚠️ ${name}: findings (report-only)"
  fi
  echo
  echo "Exit code: \`${rc}\`. See docs/security-ci.md for how to handle a finding."
  if [ -n "$output" ] && [ -s "$output" ]; then
    echo
    echo '<details><summary>Output (last 200 lines)</summary>'
    echo
    echo '```'
    tail -n 200 "$output"
    echo '```'
    echo
    echo '</details>'
  fi
} >> "$summary"

if [ "$enforce" = "true" ]; then
  echo "::error title=${name}::Findings reported (exit code ${rc}). See the job summary and docs/security-ci.md."
  exit "$rc"
fi

echo "::warning title=${name}::Findings reported (exit code ${rc}); this check is report-only. See the job summary."
exit 0
