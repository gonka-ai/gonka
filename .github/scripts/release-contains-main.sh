#!/usr/bin/env bash
# Exit 0 if RELEASE_REF contains every commit of MAIN_REF. Exit 1 and list
# the missing commits otherwise. Both refs must be present in the local clone.
set -euo pipefail

readonly missing_commit_print_limit=50

usage() {
	cat >&2 <<'EOF'
Usage:
  release-contains-main.sh --main-ref REF --release-ref REF
EOF
	exit 2
}

die() {
	printf 'release-contains-main: %s\n' "$*" >&2
	exit 1
}

main_ref=""
release_ref=""

while [[ $# -gt 0 ]]; do
	case "$1" in
	--main-ref)
		[[ $# -ge 2 ]] || die "--main-ref needs a value"
		main_ref=$2
		shift 2
		;;
	--release-ref)
		[[ $# -ge 2 ]] || die "--release-ref needs a value"
		release_ref=$2
		shift 2
		;;
	-h | --help)
		usage
		;;
	*)
		die "unknown argument: $1"
		;;
	esac
done

[[ -n "$main_ref" && -n "$release_ref" ]] || die "--main-ref and --release-ref are required"
command -v git >/dev/null || die "git not found on PATH"

if [[ "$(git rev-parse --is-shallow-repository)" == true ]]; then
	die "shallow clone: fetch full history (actions/checkout fetch-depth: 0)"
fi

main_sha=$(git rev-parse --verify --quiet "${main_ref}^{commit}") || die "cannot resolve $main_ref"
release_sha=$(git rev-parse --verify --quiet "${release_ref}^{commit}") || die "cannot resolve $release_ref"

if git merge-base --is-ancestor "$main_sha" "$release_sha"; then
	printf 'release-contains-main: %s (%s) contains %s (%s)\n' \
		"$release_ref" "$release_sha" "$main_ref" "$main_sha"
	exit 0
fi

missing_commit_count=$(git rev-list --count "$release_sha..$main_sha")
{
	printf 'release-contains-main: %s (%s) is missing %s commit(s) from %s (%s).\n' \
		"$release_ref" "$release_sha" "$missing_commit_count" "$main_ref" "$main_sha"
	printf 'Merge %s into the release branch and tag again. Missing commits (newest first):\n' "$main_ref"
	git log --format='  %h %s' --max-count="$missing_commit_print_limit" "$release_sha..$main_sha"
} >&2
exit 1
