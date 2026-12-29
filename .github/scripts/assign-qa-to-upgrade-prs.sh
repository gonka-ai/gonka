#!/usr/bin/env bash
# Assign QA to pull requests recently merged into upgrade-v* branches.
# Exits 1 if a login was not assigned: GitHub drops such logins silently,
# so the response of every assignment is checked.
set -euo pipefail

usage() {
	cat >&2 <<'EOF'
Usage:
  assign-qa-to-upgrade-prs.sh --repo OWNER/REPO --assignees LOGIN[,LOGIN...]
      [--lookback-days N] [--dry-run]
EOF
	exit 2
}

die() {
	printf 'assign-qa-to-upgrade-prs: %s\n' "$*" >&2
	exit 1
}

repo=""
assignees=""
lookback_days=3
dry_run=false

while [[ $# -gt 0 ]]; do
	case "$1" in
	--repo)
		repo=${2:-}
		shift 2
		;;
	--assignees)
		assignees=${2:-}
		shift 2
		;;
	--lookback-days)
		lookback_days=${2:-}
		shift 2
		;;
	--dry-run)
		dry_run=true
		shift
		;;
	-h | --help)
		usage
		;;
	*)
		die "unknown argument: $1"
		;;
	esac
done

[[ -n "$repo" ]] || die "--repo is required"
[[ "$lookback_days" =~ ^[1-9][0-9]*$ ]] || die "--lookback-days must be a positive integer"

read -r -a qa <<<"$(printf '%s' "$assignees" | tr ',[:upper:]' ' [:lower:]')"
[[ ${#qa[@]} -gt 0 ]] || die "--assignees is empty"

gh_bin=${GH_PATH:-gh}
command -v "$gh_bin" >/dev/null || die "gh not found on PATH"

since=$(date -u -d "${lookback_days} days ago" +%F 2>/dev/null || date -u -v"-${lookback_days}d" +%F)

includes_login() {
	[[ ",$1," == *",$2,"* ]]
}

has_qa() {
	local login
	for login in "${qa[@]}"; do
		if includes_login "$1" "$login"; then
			return 0
		fi
	done
	return 1
}

is_branch_sync() {
	local head=$1 head_repo=$2
	[[ "$head_repo" == "$repo" ]] && [[ "$head" == main || "$head" == upgrade-v* ]]
}

assign_qa() {
	local number=$1 login assigned
	local fields=() missing=()
	for login in "${qa[@]}"; do
		fields+=(-f "assignees[]=${login}")
	done
	assigned=$("$gh_bin" api -X POST "repos/${repo}/issues/${number}/assignees" "${fields[@]}" \
		--jq '[.assignees[].login | ascii_downcase] | join(",")') || return 1
	for login in "${qa[@]}"; do
		includes_login "$assigned" "$login" || missing+=("$login")
	done
	if [[ ${#missing[@]} -gt 0 ]]; then
		printf 'assign-qa-to-upgrade-prs: #%s: not assigned: %s\n' "$number" "${missing[*]}" >&2
		return 1
	fi
	printf '#%s: assigned %s\n' "$number" "${qa[*]}"
}

merged=$("$gh_bin" api --paginate -X GET search/issues \
	-f q="repo:${repo} is:pr is:merged merged:>=${since}" -f per_page=100 \
	--jq '.items[] | [.number, ([.assignees[].login | ascii_downcase] | join(","))] | @tsv')

failed=0
while IFS=$'\t' read -r number assigned; do
	[[ -n "$number" ]] || continue
	if has_qa "$assigned"; then
		continue
	fi
	refs=$("$gh_bin" api "repos/${repo}/pulls/${number}" \
		--jq '[.base.ref, .head.ref, (.head.repo.full_name // "")] | @tsv')
	IFS=$'\t' read -r base head head_repo <<<"$refs"
	[[ "$base" == upgrade-v* ]] || continue
	if is_branch_sync "$head" "$head_repo"; then
		continue
	fi
	if [[ "$dry_run" == true ]]; then
		printf '#%s (%s <- %s): would assign %s\n' "$number" "$base" "$head" "${qa[*]}"
		continue
	fi
	assign_qa "$number" || failed=1
done <<<"$merged"

exit "$failed"
