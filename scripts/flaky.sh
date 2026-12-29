#!/bin/sh
# flaky.sh <test files>: runs the Test functions that the given Go test files
# add or change since BASE (default HEAD~1, the previous commit) twenty times
# under the race detector, one go test per package, and fails naming each test
# that failed and the run it first failed on (#265).
set -u

base=${BASE:-HEAD~1}
if [ "${1:-}" = "--base" ]; then
	[ "$#" -ge 2 ] || { echo "flaky: --base needs a commit" >&2; exit 2; }
	base=$2
	shift 2
fi
git rev-parse --verify "$base^{commit}" >/dev/null 2>&1 || { echo "flaky: cannot resolve base $base" >&2; exit 2; }
count=20
list=$(mktemp)
summary=$(mktemp)
trap 'rm -f "$list" "$summary"' EXIT

go run "$(dirname "$0")/testselect/main.go" "$base" "$@" >"$list" || exit 2

if [ ! -s "$list" ]; then
	echo "flaky: no new or changed tests"
	exit 0
fi

status=0
for pkg in $(cut -d' ' -f1 "$list" | sort -u); do
	names=$(awk -v pkg="$pkg" '$1 == pkg { print $2 }' "$list" | sort -u | paste -sd '|' -)
	echo "flaky: go test -race -count=$count -run '^($names)\$' $pkg"
	out=$(go test -timeout=40m -race -count="$count" -v -run "^($names)\$" "$pkg" 2>&1)
	rc=$?
	[ "$rc" -eq 0 ] && continue
	status=1
	# Counts the runs of each top-level test and names its first failing run;
	# the lines of passing runs are left out. The names go to the summary,
	# printed after the last package, since a checkpoint keeps only the tail.
	printf '%s\n' "$out" | awk -v pkg="$pkg" -v count="$count" -v summary="$summary" '
		/^=== RUN / && $3 !~ /\// { runs[$3]++; next }
		/^=== (RUN|PAUSE|CONT|NAME) / || /^ *--- PASS: / || /^PASS$/ { next }
		/^--- FAIL: / {
			if (!($3 in first)) { first[$3] = runs[$3]; order[++n] = $3 }
			failed[$3]++
		}
		{ print }
		END {
			for (i = 1; i <= n; i++)
				printf "flaky: %s failed on run %d of %d in %s (%d of %d runs failed)\n", order[i], first[order[i]], count, pkg, failed[order[i]], count >>summary
			if (n == 0) printf "flaky: go test failed in %s\n", pkg >>summary
		}'
done
cat "$summary"
exit "$status"
