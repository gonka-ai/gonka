#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
check=$script_dir/release-contains-main.sh
chmod +x "$check"

tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT

fail() {
	printf 'release-contains-main_test: %s\n' "$*" >&2
	exit 1
}

export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com
export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

repo=$tmpdir/repo
git init --quiet --initial-branch=main "$repo"
cd "$repo" || exit 1

commit() {
	local message=$1
	git commit --quiet --allow-empty --message "$message"
}

commit "base"
git branch release/v0.2.17
commit "main fix after branch cut"

git switch --quiet release/v0.2.17
commit "release-only bump"

output=$tmpdir/output
if "$check" --main-ref main --release-ref release/v0.2.17 2>"$output"; then
	fail "release without the main fix should fail"
fi
grep -q 'missing 1 commit(s)' "$output" || fail "should count the missing commit: $(cat "$output")"
grep -q 'main fix after branch cut' "$output" || fail "should list the missing commit: $(cat "$output")"

git merge --quiet --no-edit main
"$check" --main-ref main --release-ref release/v0.2.17 >/dev/null \
	|| fail "release with main merged should pass"
"$check" --main-ref main --release-ref main >/dev/null \
	|| fail "main against itself should pass"

git tag --annotate --message "release v0.2.17" release/v0.2.17-annotated
annotated_tag_object=$(git rev-parse release/v0.2.17-annotated)
[[ "$(git cat-file -t "$annotated_tag_object")" == tag ]] || fail "fixture should be an annotated tag object"
"$check" --main-ref main --release-ref "$annotated_tag_object" >/dev/null \
	|| fail "annotated tag object of a release with main merged should pass"

if "$check" --main-ref 2>"$output"; then
	fail "flag without a value should fail"
fi
grep -q -- '--main-ref needs a value' "$output" || fail "should name the flag without a value: $(cat "$output")"

if "$check" --main-ref main 2>"$output"; then
	fail "missing --release-ref should fail"
fi
grep -q 'are required' "$output" || fail "should report the missing argument: $(cat "$output")"

if "$check" --main-ref main --release-ref no-such-ref 2>"$output"; then
	fail "unknown release ref should fail"
fi
grep -q 'cannot resolve no-such-ref' "$output" || fail "should name the unknown ref: $(cat "$output")"

shallow=$tmpdir/shallow
git clone --quiet --depth 1 --branch main "file://$repo" "$shallow"
cd "$shallow" || exit 1
if "$check" --main-ref origin/not-fetched-in-shallow-clone --release-ref HEAD 2>"$output"; then
	fail "shallow clone should fail"
fi
grep -q 'shallow clone' "$output" || fail "should explain the shallow clone: $(cat "$output")"

printf 'release-contains-main_test: ok\n'
