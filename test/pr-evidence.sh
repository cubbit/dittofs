#!/usr/bin/env bash
#
# A pull request says how its change was verified.
#
# The Testing section of .github/pull_request_template.md opens with two
# fields (.github/instructions/pr-opening.instructions.md, "Verification
# evidence"):
#
#   - Fails without the fix: for a fix, the new test, run on the base without
#     the fix, and the line it fails on;
#   - Ran: each test command, and where it ran: local, CI, or a ditto-run job.
#
# This fails a body with no `## Testing` section, or whose section lacks a
# field, leaves one empty, leaves the template's placeholder in one, or says
# `not applicable` in one with no reason after it. `not applicable: <why>`
# fills a field that does not apply, as Fails without the fix on a docs-only
# change. Whether the evidence holds is the reviewer's call: the check only
# makes sure it is there.
#
# A field runs from its label to the next heading or the next list item that
# is not indented, so its evidence may go on in an indented list or a code
# block. HTML comments are not text: the template's guidance lives in them,
# so a field holding only its comment is empty. A `#` line inside a fenced
# code block is not a heading.
#
# Usage: test/pr-evidence.sh [FILE]   (the body; standard input without FILE)

set -euo pipefail

# The template's placeholders. A field that still holds one was not filled.
PLACEHOLDERS=(
	'<the new test, and the line it fails on, run on the base>'
	'<command>'
	'<local, CI, or ditto-run job N>'
	'<why>'
)

failures=0
refuse() {
	failures=$((failures + 1))
	if [ -n "${GITHUB_ACTIONS:-}" ]; then echo "::error::$1"; else echo "error: $1" >&2; fi
}

# Prints "section 1" when the body has a `## Testing` section, then one line
# per field found in it: its key, a tab, and its text on one line.
fields() {
	awk '
		function append(text) {
			if (field != "") { val[field] = val[field] " " text; has[field] = 1 }
		}
		{
			sub(/\r$/, "")
			line = $0
			if (fence != "") {
				t = line; sub(/^[ \t]+/, "", t)
				if (substr(t, 1, 3) == fence) fence = ""
				if (section) append(line)
				next
			}
			# Drop HTML comments, which may span lines.
			out = ""
			while (line != "") {
				if (comment) {
					i = index(line, "-->")
					if (i == 0) { line = ""; break }
					line = substr(line, i + 3); comment = 0
				} else {
					i = index(line, "<!--")
					if (i == 0) { out = out line; line = "" }
					else { out = out substr(line, 1, i - 1); line = substr(line, i + 4); comment = 1 }
				}
			}
			line = out
			t = line; sub(/^[ \t]+/, "", t)
			if (substr(t, 1, 3) == "```" || substr(t, 1, 3) == "~~~") {
				fence = substr(t, 1, 3)
				if (section) append(line)
				next
			}
			# A heading: up to three spaces, then one to six #.
			if (line ~ /^ ? ? ?#+([ \t]|$)/) {
				h = t; level = 0
				while (substr(h, 1, 1) == "#") { h = substr(h, 2); level++ }
				if (level <= 6) {
					field = ""
					sub(/^[ \t]+/, "", h); sub(/[ \t#]+$/, "", h)
					if (level <= 2) section = (tolower(h) == "testing")
					if (section) seen = 1
					next
				}
			}
			if (!section) next
			# A label: an optional list marker, then the field name, bold or
			# not, and its colon.
			s = tolower(t); sub(/^[-*+][ \t]+/, "", s)
			f = ""
			if (match(s, /^[*_]*fails without the fix[*_]*[ \t]*:[*_]*/)) f = "fails"
			else if (match(s, /^[*_]*ran[*_]*[ \t]*:[*_]*/)) f = "ran"
			if (f != "") {
				field = f; has[f] = 1
				# The text after the label, in its own case.
				u = t; sub(/^[-*+][ \t]+/, "", u)
				append(substr(u, RLENGTH + 1))
				next
			}
			if (line ~ /^([-*+]|[0-9]+[.)])([ \t]|$)/) { field = ""; next }
			append(line)
		}
		END {
			if (seen) print "section\t1"
			for (f in has) print f "\t" val[f]
		}
	'
}

# judge LABEL TEXT: the field LABEL, which holds TEXT.
judge() {
	local label=$1 text=$2 p lower
	for p in "${PLACEHOLDERS[@]}"; do
		if [[ "$text" == *"$p"* ]]; then
			refuse "\"$label:\" still holds the template's placeholder $p: replace it with the evidence, or with not applicable: and the reason."
			return
		fi
	done
	if ! [[ "$text" =~ [[:alnum:]] ]]; then
		refuse "\"$label:\" is empty: $(hint "$label"), or not applicable: and the reason."
		return
	fi
	lower=$(printf '%s' "$text" | tr '[:upper:]' '[:lower:]')
	if [[ "$lower" =~ ^[[:space:]*_]*(not[[:space:]]+applicable|n/a) ]]; then
		if ! [[ "${lower:${#BASH_REMATCH[0]}}" =~ [[:alnum:]] ]]; then
			refuse "\"$label:\" says not applicable with no reason: write not applicable: and why, such as a docs-only change."
		fi
	fi
}

hint() {
	case "$1" in
	Ran) echo "name each test command and where it ran: local, CI, or the ditto-run job number" ;;
	*) echo "for a fix, run the new test on the base without the fix and quote the line it fails on" ;;
	esac
}

main() {
	local body found section=0 fails="" ran="" has_fails=0 has_ran=0 key text
	body=$(cat "${1:-/dev/stdin}")
	found=$(printf '%s\n' "$body" | fields)
	while IFS=$'\t' read -r key text; do
		case "$key" in
		section) section=1 ;;
		fails) has_fails=1 fails=$text ;;
		ran) has_ran=1 ran=$text ;;
		esac
	done <<<"$found"

	if [ "$section" -eq 0 ]; then
		refuse "the body has no \"## Testing\" section: add it from .github/pull_request_template.md, with its fields \"Fails without the fix:\" and \"Ran:\" (.github/instructions/pr-opening.instructions.md, \"Verification evidence\")."
		return 1
	fi
	if [ "$has_fails" -eq 0 ]; then
		refuse "the Testing section has no \"Fails without the fix:\" field: add it from .github/pull_request_template.md."
	else
		judge "Fails without the fix" "$fails"
	fi
	if [ "$has_ran" -eq 0 ]; then
		refuse "the Testing section has no \"Ran:\" field: add it from .github/pull_request_template.md."
	else
		judge "Ran" "$ran"
	fi
	[ "$failures" -eq 0 ]
}

main "$@"
