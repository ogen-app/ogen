#!/usr/bin/env bash
# Print the Go packages `make test-affected` runs, one ./path per line: the
# packages with files changed since this branch left BASE (default origin/main,
# uncommitted and untracked files included), plus every package whose tests
# import one of them, directly or not. Prints ./... when a change can't be
# traced through imports, and nothing when no Go package changed.
#
# A changed file counts for the nearest package directory above it, so an
# embedded migration, prompt template or testdata file reruns the package that
# reads it. Files outside every package (docs, workers, Dockerfiles) are ignored.
set -euo pipefail

base=${BASE:-origin/main}
cd "$(git rev-parse --show-toplevel)"

# Each step on its own so a failure (an unknown BASE, say) stops the script
# instead of reading as "nothing changed".
fork=$(git merge-base "$base" HEAD)
changed=$({
	git diff --name-only "$fork" &&
		git ls-files --others --exclude-standard
} | sort -u)
[[ -n "$changed" ]] || exit 0

# Changes that alter every build or how the suite runs.
if grep -qxE 'go\.mod|go\.sum|Makefile|scripts/(test-remote|affected-packages)\.sh' <<<"$changed"; then
	echo ./...
	exit 0
fi

module=$(go list -m)
# Directory → import path for every package in the module.
pkgs=$(go list -e -f '{{.Dir}}	{{.ImportPath}}' ./...)
root=$(pwd)

pkgOf() { awk -F'\t' -v d="$root/$1" '$1 == d { print $2; exit }' <<<"$pkgs"; }

touched=$(while read -r file; do
	dir=$(dirname "$file")
	# A deleted package is gone from go list, so its importers can't be traced
	# through it: their now-broken imports need the full suite.
	if [[ "$file" == *.go && ! -e "$file" && -z "$(pkgOf "$dir")" ]]; then
		echo ALL
		break
	fi
	while :; do
		pkg=$(pkgOf "$dir")
		if [[ -n "$pkg" ]]; then
			echo "$pkg"
			break
		fi
		[[ "$dir" == . ]] && break
		dir=$(dirname "$dir")
	done
done <<<"$changed" | sort -u)
if grep -qx ALL <<<"$touched"; then
	echo ./...
	exit 0
fi
[[ -n "$touched" ]] || exit 0

# Each test binary (pkg.test) lists everything it links, test-only imports of
# both internal and external tests included. Deps of a test variant carry a
# " [pkg.test]" suffix, hence the tab separator and the strip.
go list -e -test -f '{{.ImportPath}}{{range .Deps}}	{{.}}{{end}}' ./... |
	TOUCHED="$touched" awk -F'\t' -v module="$module" '
		BEGIN { n = split(ENVIRON["TOUCHED"], t, "\n"); for (i = 1; i <= n; i++) hit[t[i]] = 1 }
		$1 ~ /\.test$/ {
			pkg = substr($1, 1, length($1) - 5)
			found = (pkg in hit)
			for (i = 2; i <= NF && !found; i++) {
				dep = $i
				sub(/ \[.*\]$/, "", dep)
				if (dep in hit) found = 1
			}
			if (found) print "." substr(pkg, length(module) + 1)
		}' | sort -u
