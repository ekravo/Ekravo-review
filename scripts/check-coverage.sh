#!/bin/sh
# check-coverage.sh - enforce a per-package coverage floor.
#
# `go test -cover ./...` reports coverage per package but never fails on a low
# number, so a package can regress from 67% to 20% with CI still green. This
# script is the floor: every package that contains statements must reach
# ${MIN_COVERAGE:-60}%. Packages with no statements (for example
# internal/version, which is vars only) are skipped.
#
# Usage: scripts/check-coverage.sh [coverage-profile]
#        With no argument it runs `go test -cover ./...` and parses the
#        "ok <pkg> coverage: N.N% of statements" lines. With a profile (as
#        written by `go test -coverprofile=...`) it parses that profile
#        instead, so CI can reuse the profile it already produced and does not
#        run the suite twice.
# Env:   MIN_COVERAGE - per-package floor in percent (default 60).
# Exit:  0 when every package meets the floor, 1 otherwise.

set -eu

# Resolve the repository root from this script's location so the check works
# from any working directory (make, CI, or a developer's shell).
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
repo_root=$(CDPATH= cd -- "${script_dir}/.." && pwd)
cd "${repo_root}"

min=${MIN_COVERAGE:-60}
profile=""

while [ "$#" -gt 0 ]; do
	case "$1" in
	-h | --help)
		# Print the header block only, stopping at the first non-comment line so
		# adding a header line can never silently truncate the usage text.
		awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"
		exit 0
		;;
	-*)
		echo "check-coverage: unknown argument: $1" >&2
		exit 2
		;;
	*)
		profile=$1
		;;
	esac
	shift
done

if ! awk -v m="${min}" 'BEGIN { exit !(m ~ /^[0-9]+([.][0-9]+)?$/ && m >= 0 && m <= 100) }'; then
	echo "check-coverage: MIN_COVERAGE must be a number between 0 and 100, got '${min}'" >&2
	exit 2
fi

if [ -n "${profile}" ]; then
	if [ ! -f "${profile}" ]; then
		echo "check-coverage: coverage profile '${profile}' not found" >&2
		exit 1
	fi
	# A profile line is "importpath/file.go:start,end numStmts count". Sum the
	# statements per package directory and count a statement as covered when
	# its execution count is non-zero: the same arithmetic go tool cover does.
	rows=$(
		awk 'NR > 1 && NF >= 3 {
			split($1, parts, ":")
			n = split(parts[1], segs, "/")
			pkg = ""
			for (i = 1; i < n; i++) pkg = pkg (i > 1 ? "/" : "") segs[i]
			total[pkg] += $2
			if ($3 + 0 > 0) covered[pkg] += $2
		}
		END {
			for (pkg in total)
				if (total[pkg] > 0)
					printf "%s %.1f\n", pkg, 100 * covered[pkg] / total[pkg]
		}' "${profile}"
	)
else
	if ! out=$(go test -cover ./... 2>&1); then
		printf '%s\n' "${out}"
		echo "check-coverage: go test failed; cannot measure coverage" >&2
		exit 1
	fi
	rows=$(
		printf '%s\n' "${out}" |
			awk '$1 == "ok" {
				for (i = 3; i < NF; i++)
					if ($i == "coverage:" && $(i + 1) ~ /^[0-9]+\.[0-9]+%$/) {
						pct = $(i + 1)
						sub(/%$/, "", pct)
						print $2, pct
						break
					}
			}'
	)
fi

if [ -z "${rows}" ]; then
	echo "check-coverage: error: no package coverage reported (nothing to check)" >&2
	exit 1
fi

# Print the table lowest-coverage-first so the packages closest to the floor
# are at the bottom, then name every package that broke it.
if ! printf '%s\n' "${rows}" | awk -v min="${min}" '
	{
		n++
		pkg[n] = $1
		pct[n] = $2 + 0
	}
	END {
		for (i = 1; i <= n; i++)
			for (j = i + 1; j <= n; j++)
				if (pct[j] < pct[i] || (pct[j] == pct[i] && pkg[j] < pkg[i])) {
					t = pct[i]; pct[i] = pct[j]; pct[j] = t
					t = pkg[i]; pkg[i] = pkg[j]; pkg[j] = t
				}
		printf "%-9s %s\n", "COVERAGE", "PACKAGE"
		for (i = 1; i <= n; i++) {
			flag = ""
			if (pct[i] < min + 0) {
				flag = "  <-- below " min "%"
				failed++
				failing = failing (failed > 1 ? "\n         " : "") pkg[i]
			}
			printf "%-9s %s%s\n", sprintf("%.1f%%", pct[i]), pkg[i], flag
		}
		if (failed > 0) {
			printf "\ncheck-coverage: %d of %d packages are below the %s%% floor:\n         %s\n", \
				failed, n, min, failing
			exit 1
		}
		printf "\ncheck-coverage: all %d packages are at or above the %s%% floor\n", n, min
	}'
then
	exit 1
fi
