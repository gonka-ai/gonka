#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
assign=$script_dir/assign-qa-to-upgrade-prs.sh
chmod +x "$assign"

tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT

fail() {
	printf 'assign-qa-to-upgrade-prs_test: %s\n' "$*" >&2
	exit 1
}

state=$tmpdir/gh
mkdir -p "$state/bin"
cat >"$state/bin/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$FAKE_GH_STATE/argv.log"
filter=.
fixture=""
while [[ $# -gt 0 ]]; do
	case "$1" in
	--jq)
		filter=$2
		shift
		;;
	search/issues) fixture=search.json ;;
	repos/*/pulls/*) fixture=pull-${1##*/}.json ;;
	repos/*/issues/*/assignees) fixture=assigned.json ;;
	esac
	shift
done
[[ -n "$fixture" ]] || exit 2
jq -r "$filter" "$FAKE_GH_STATE/$fixture"
EOF
chmod +x "$state/bin/gh"
export FAKE_GH_STATE=$state
export GH_PATH=$state/bin/gh

pull() {
	printf '{"base":{"ref":"%s"},"head":{"ref":"%s","repo":{"full_name":"%s"}}}\n' "$2" "$3" "$4" \
		>"$state/pull-$1.json"
}

cat >"$state/search.json" <<'EOF'
{"items": [
  {"number": 1, "assignees": []},
  {"number": 2, "assignees": [{"login": "QA-One"}]},
  {"number": 3, "assignees": []},
  {"number": 4, "assignees": []},
  {"number": 5, "assignees": [{"login": "dev"}]},
  {"number": 6, "assignees": []}
]}
EOF
pull 1 upgrade-v0.2.18 fix/a gonka-ai/gonka
pull 3 main feature/b gonka-ai/gonka
pull 4 upgrade-v0.2.18 main gonka-ai/gonka
pull 5 upgrade-v0.2.18-sdk main someone/gonka
pull 6 upgrade-v0.2.18-sdk upgrade-v0.2.18 gonka-ai/gonka

run() {
	"$assign" --repo gonka-ai/gonka --assignees 'QA-One, qa-two' "$@"
}

out=$(run --dry-run)
[[ "$out" == *'#1 (upgrade-v0.2.18 <- fix/a): would assign qa-one qa-two'* ]] \
	|| fail "dry run should list #1"
[[ "$out" == *'#5 (upgrade-v0.2.18-sdk <- main): would assign'* ]] \
	|| fail "dry run should list fork PR #5 from a branch named main"
[[ $(wc -l <<<"$out") -eq 2 ]] || fail "dry run should list only #1 and #5, got: $out"
if grep -q 'POST' "$state/argv.log"; then
	fail "dry run must not assign"
fi
if grep -q 'pulls/2' "$state/argv.log"; then
	fail "PR with QA already assigned should be skipped"
fi

printf '{"assignees":[{"login":"dev"},{"login":"qa-one"},{"login":"QA-Two"}]}\n' >"$state/assigned.json"
out=$(run)
[[ "$out" == *'#1: assigned qa-one qa-two'* && "$out" == *'#5: assigned qa-one qa-two'* ]] \
	|| fail "should assign #1 and #5, got: $out"
grep -q 'POST repos/gonka-ai/gonka/issues/1/assignees -f assignees\[\]=qa-one -f assignees\[\]=qa-two' \
	"$state/argv.log" || fail "should post both logins"

printf '{"assignees":[{"login":"qa-one"}]}\n' >"$state/assigned.json"
if out=$(run 2>&1); then
	fail "dropped login should fail the run"
fi
[[ "$out" == *'#1: not assigned: qa-two'* ]] || fail "should name the dropped login, got: $out"

if "$assign" --repo gonka-ai/gonka --assignees ' ' 2>/dev/null; then
	fail "empty assignee list should fail"
fi

printf 'assign-qa-to-upgrade-prs_test: ok\n'
