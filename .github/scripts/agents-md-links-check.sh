#!/usr/bin/env bash
# Usage: agents-md-links-check.sh
# Lists the relative links in tracked AGENTS.md files whose target does not exist and exits 1 if there are any.
set -euo pipefail

broken=$(
  git ls-files -z -- 'AGENTS.md' '*/AGENTS.md' | while IFS= read -r -d '' file; do
    { grep -oE '\]\([^)]+\)' "$file" || true; } | sed -E 's/^\]\(//; s/\)$//' | while IFS= read -r target; do
      path=${target%%#*}
      case "$target" in *://* | mailto:*) continue ;; esac
      if [ -n "$path" ] && [ ! -e "$(dirname "$file")/$path" ]; then
        echo "$file: $target"
      fi
    done
  done
)
if [ -n "$broken" ]; then
  echo "AGENTS.md links to paths that do not exist:"
  echo "$broken"
  exit 1
fi
