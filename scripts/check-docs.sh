#!/bin/sh
# check-docs.sh - every configuration key documented in docs/ and .env.example
# must exist in internal/config/config.go.
#
# A key that is documented but not implemented is worse than an undocumented
# key: a reader sets it, nothing happens, and there is no error. This script is
# the CI guard for that class of drift (run by .github/workflows/ci.yml).
#
# Every documented key prefix is covered: ADDR DB_PATH STATE_FILE LOG_ WORKERS
# QUEUE_SIZE MAX_ AUTO_ SKIP_ RECHECK_ POLL_ POLLER_ IGNORE_ REPO_URL WEBHOOK_
# CONTEXT_ LLM_ WEB_ DASHBOARD_ GITHUB_ BOT_. A prefix only matches as a whole
# word, so WEBHOOK_SECRET is not treated as a WEB_ key.
#
# Usage: scripts/check-docs.sh [--verbose]
# Exit:  0 when every documented key exists, 1 otherwise.

set -eu

# Resolve the repository root from this script's location so the check works
# from any working directory (make, CI, or a developer's shell).
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
repo_root=$(CDPATH= cd -- "${script_dir}/.." && pwd)
cd "${repo_root}"

config_file="internal/config/config.go"
docs_dir="docs"
env_example=".env.example"
prefixes='ADDR|DB_PATH|STATE_FILE|LOG_|WORKERS|QUEUE_SIZE|MAX_|AUTO_|SKIP_|RECHECK_|POLL_|POLLER_|IGNORE_|REPO_URL|WEBHOOK_|CONTEXT_|LLM_|WEB_|DASHBOARD_|GITHUB_|BOT_'

verbose=0
for arg in "$@"; do
	case "${arg}" in
	--verbose | -v) verbose=1 ;;
	-h | --help)
		# Print the header block only, stopping at the first non-comment line so
		# adding a header line can never silently truncate the usage text.
		awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"
		exit 0
		;;
	*)
		echo "check-docs: unknown argument: ${arg}" >&2
		exit 2
		;;
	esac
done

if [ ! -f "${config_file}" ]; then
	echo "check-docs: ${config_file} not found (run from a full checkout)" >&2
	exit 1
fi

scan_paths=""
if [ -d "${docs_dir}" ]; then
	scan_paths="${docs_dir}"
else
	echo "check-docs: warning: ${docs_dir}/ not found, checking ${env_example} only" >&2
fi
if [ -f "${env_example}" ]; then
	scan_paths="${scan_paths} ${env_example}"
else
	echo "check-docs: warning: ${env_example} not found" >&2
fi
if [ -z "${scan_paths}" ]; then
	echo "check-docs: nothing to scan" >&2
	exit 1
fi

# Documented keys: strip the leading boundary character that grep keeps so a
# key inside backticks or a table cell still yields the bare key. Keys always
# start with an upper-case letter, so 's/^[^A-Z]//' only removes punctuation.
documented=$(
	# shellcheck disable=SC2086 # scan_paths is an intentional word list.
	grep -rhoE "(^|[^A-Za-z0-9_])(${prefixes})[A-Z0-9_]+" ${scan_paths} |
		sed 's/^[^A-Z]//' |
		sort -u
)

if [ -z "${documented}" ]; then
	echo "check-docs: error: no documented configuration keys found under ${scan_paths}" >&2
	exit 1
fi

# Every documented key must be read by config.go: no baseline, no exceptions.
checked=0
missing=0
for key in ${documented}; do
	checked=$((checked + 1))
	# Config keys are read through string literals in config.go, so a quoted
	# occurrence is the definition.
	if grep -qF "\"${key}\"" "${config_file}"; then
		if [ "${verbose}" -eq 1 ]; then
			echo "ok    ${key}"
		fi
		continue
	fi
	missing=$((missing + 1))
	echo "error: ${key} is documented but is not read by ${config_file}" >&2
	# shellcheck disable=SC2086 # see above.
	grep -rnF "${key}" ${scan_paths} 2>/dev/null |
		cut -d: -f1,2 |
		sed 's/^/         documented at /' >&2
	echo "         fix: implement ${key} in ${config_file}, or correct the documentation." >&2
done

if [ "${missing}" -ne 0 ]; then
	echo "check-docs: ${missing} of ${checked} documented keys are not implemented" >&2
	exit 1
fi

echo "check-docs: ${checked} documented configuration keys verified against ${config_file}"
