#!/bin/sh
# check-links.sh - every relative Markdown link must resolve.
#
# For each `](target)` in the repository's .md files:
#   - an http(s)/mailto target is skipped (no network access in CI);
#   - the file part must exist relative to the linking file;
#   - a `#anchor` part must match a heading slug in the target file.
#
# Usage: scripts/check-links.sh [--verbose]
# Exit:  0 when every relative link resolves, 1 otherwise.

set -eu

# Resolve the repository root from this script's location so the check works
# from any working directory (make, CI, or a developer's shell).
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
repo_root=$(CDPATH= cd -- "${script_dir}/.." && pwd)
cd "${repo_root}"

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
		echo "check-links: unknown argument: ${arg}" >&2
		exit 2
		;;
	esac
done

# GitHub heading anchor: lower-case, drop backticks and any character that is
# not a letter, digit, space, underscore or hyphen, then spaces become hyphens.
slugify() {
	printf '%s\n' "$1" |
		tr '[:upper:]' '[:lower:]' |
		sed 's/`//g' |
		sed 's/[^a-z0-9 _-]//g' |
		sed 's/^[[:space:]]*//; s/[[:space:]]*$//' |
		tr ' ' '-'
}

# Print the anchor slugs of a Markdown file, one per line.
anchors_of() {
	grep -E '^#{1,6}[[:space:]]' "$1" |
		sed -E 's/^#{1,6}[[:space:]]+//' |
		sed -E 's/[[:space:]]+#*[[:space:]]*$//' |
		while IFS= read -r heading; do
			slugify "${heading}"
		done
}

files=$(find . -name '*.md' -not -path './node_modules/*' -not -path './bin/*' -not -path './.git/*' | sort)
if [ -z "${files}" ]; then
	echo "check-links: error: no Markdown files found" >&2
	exit 1
fi

checked=0
broken=0
for src in ${files}; do
	src_dir=$(dirname -- "${src}")
	# One target per line; the leading `](` and trailing `)` are stripped below.
	# shellcheck disable=SC2016 # the pattern is intentionally literal.
	targets=$(grep -oE '\]\([^)]*\)' "${src}" 2>/dev/null | sed -e 's/^](//' -e 's/)$//' || true)
	[ -n "${targets}" ] || continue

	while IFS= read -r target; do
		[ -n "${target}" ] || continue
		# Drop an optional link title and any angle-bracket wrapper.
		target=$(printf '%s' "${target}" | sed -E 's/[[:space:]]+".*"$//; s/^<//; s/>$//')
		[ -n "${target}" ] || continue

		case "${target}" in
		'#'*) ;;
		*://* | mailto:* | tel:* | data:*)
			[ "${verbose}" -eq 1 ] && echo "skip  ${src}: ${target} (external)"
			continue
			;;
		esac

		checked=$((checked + 1))
		path=${target%%#*}
		anchor=""
		case "${target}" in
		*'#'*) anchor=${target#*#} ;;
		esac

		if [ -z "${path}" ]; then
			link_file=${src}
		else
			link_file="${src_dir}/${path}"
		fi

		if [ ! -e "${link_file}" ]; then
			broken=$((broken + 1))
			echo "check-links: ${src}: missing file '${path}'" >&2
			continue
		fi

		if [ -n "${anchor}" ]; then
			if [ ! -f "${link_file}" ]; then
				broken=$((broken + 1))
				echo "check-links: ${src}: '${path}#${anchor}' targets a non-Markdown file" >&2
				continue
			fi
			if ! anchors_of "${link_file}" | grep -qxF -- "${anchor}"; then
				broken=$((broken + 1))
				echo "check-links: ${src}: missing heading '#${anchor}' in '${path}'" >&2
				continue
			fi
		fi

		[ "${verbose}" -eq 1 ] && echo "ok    ${src}: ${target}"
	done <<EOF
${targets}
EOF
done

if [ "${broken}" -ne 0 ]; then
	echo "check-links: ${broken} of ${checked} relative links are broken" >&2
	exit 1
fi
echo "check-links: ${checked} relative links resolved (files and heading anchors)"
