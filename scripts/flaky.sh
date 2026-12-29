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

# changed prints the names of the Test functions of a Go test file that hold
# a line changed since base: a line the diff adds, or the line a removal
# follows. A helper change selects every test in the package conservatively.
# Every line of a file that is new since base counts as changed.
changed() {
	if git cat-file -e "$base:./$1" 2>/dev/null; then
		all=0
		lines=$(git diff -U0 --no-color "$base" -- "$1" | awk '
			/^@@ / {
				split(substr($3, 2), a, ",")
				n = (a[2] == "") ? 1 : a[2]
				if (n == 0) printf "%d ", a[1]
				for (i = 0; i < n; i++) printf "%d ", a[1] + i
			}')
		# The caller also selects unchanged tests affected by production edits.
		[ -n "$lines" ] || all=1
	else
		all=1
		lines=
	fi
	awk -v all="$all" -v lines="$lines" '
		BEGIN { n = split(lines, l, " "); for (i = 1; i <= n; i++) hit[l[i]] = 1 }
		/^func / {
			cur = ""
			if ($0 ~ /^func Test[^ (]*[ \t]*\(/) {
				cur = substr($0, 6)
				sub(/[ \t(].*/, "", cur)
				names[cur] = 1
			}
		}
		/^(var|const|type|import|package)[ \t(]/ { cur = "" }
		(all || NR in hit) && cur != "" { found[cur] = 1 }
		NR in hit && cur == "" && $0 !~ /^[ \t]*$/ { uncertain = 1 }
		/^}/ || /^func .*}[ \t]*(\/\/.*)?$/ { cur = "" }
		END {
			if (uncertain || (all && length(names) == 0)) print "Test.*"
			else { for (name in found) print name }
		}' "$1"
}

for file in "$@"; do
	case $file in *_test.go) ;; *) continue ;; esac
	[ -f "$file" ] || continue
	file=${file#./}
	dir=$(dirname "$file")
	for name in $(changed "$file"); do
		printf '%s %s\n' "./${dir#./}" "$name" >>"$list"
	done
done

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
