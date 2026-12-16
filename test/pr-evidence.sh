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
# This fails a body with no Testing section, or whose section lacks a field,
# leaves one empty, leaves the template's placeholder in one, or says
# `not applicable` in one with no reason after it. `not applicable: <why>`
# fills a field that does not apply, as Fails without the fix on a docs-only
# change. Whether the evidence holds is the reviewer's call: the check only
# makes sure it is there.
#
# The Testing section opens at a heading titled Testing, at any level, its
# bold or italic marks and a trailing colon dropped (`## Testing`, `# Testing`,
# `### **Testing:**`), and closes at the next heading of its own level or
# above, and at any level-1 or level-2 heading. A label may sit in a bulleted
# or numbered list item, behind a checkbox, and carry a note in brackets
# before its colon (`**Ran (CI):**`).
#
# A field runs from its label to the next heading, the next list item that is
# not indented, or the first line after a blank line that is neither indented
# nor the opening of a fenced code block. So its evidence may go on in an
# indented list or a code block, and a paragraph that follows it is not part
# of it. HTML comments are not text, and a blank line inside one is not a
# blank line: the template's guidance lives in them, so a field holding only
# its comment is empty. A placeholder counts only outside code spans and
# fenced code blocks, so `dfs <command>` quoted as code is evidence. A code
# span here ends with its line, so one that wraps onto the next line hides
# nothing, and a placeholder in an indented code block still counts: keep a
# span on one line, and fence such a block.
#
# Fences follow CommonMark closely enough for a PR body: a `#` line inside one
# is not a heading; it closes only on a run of its own character at least as
# long as the one that opened it, indented at most three columns more than
# the opener; and a backtick line with another backtick after its run, as
# ```x``` in a sentence, opens none.
#
# Usage: test/pr-evidence.sh [FILE]   (the body; standard input without FILE)

set -euo pipefail

# The template's placeholders. A field that still holds one outside code was
# not filled.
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

# Prints "section" when the body has a Testing section, then one line per
# field found in it: its key, its text, and its text outside code, on one line
# and parted by the unit separator (\037), since either may be empty.
fields() {
	awk '
		# The length of the run of character c that starts s.
		function run(s, c,   n) {
			n = 0
			while (substr(s, n + 1, 1) == c) n++
			return n
		}
		# The columns of white space that start s, a tab reaching the next
		# multiple of four.
		function indent(s,   i, w, ch) {
			w = 0
			for (i = 1; i <= length(s); i++) {
				ch = substr(s, i, 1)
				if (ch == " ") w++
				else if (ch == "\t") w += 4 - w % 4
				else break
			}
			return w
		}
		# Adds to the field f the pieces of s outside its code spans: a span
		# runs from a run of backticks to the next run of exactly as many, and
		# a run with no match is text. One pass over s and one over its runs,
		# and pieces rather than a growing string, so a long line of runs that
		# never close costs no more than its length.
		function uncode(s, f,   part, n, txt, len, m, k, nxt, last, i) {
			# Cut s at each backtick: a run of len backticks leaves len - 1
			# empty parts between the texts on either side of it.
			n = split(s, part, "`")
			txt[1] = part[1]; m = 0; k = 2
			while (k <= n) {
				m++; len[m] = 1
				while (k < n && part[k] == "") { len[m]++; k++ }
				txt[m + 1] = part[k]; k++
			}
			# The next run of the same length after each run, or 0.
			for (i = m; i >= 1; i--) {
				nxt[i] = (len[i] in last) ? last[len[i]] : 0
				last[len[i]] = i
			}
			piece[f, ++pieces[f]] = txt[1]; i = 1
			while (i <= m) {
				# A run with no match stays text: one backtick keeps the texts
				# on either side of it apart.
				if (nxt[i]) i = nxt[i]
				else piece[f, ++pieces[f]] = "`"
				piece[f, ++pieces[f]] = txt[i + 1]; i++
			}
		}
		function append(text, code) {
			if (field == "") return
			# The separator of the output, so the body cannot forge a field.
			gsub("\037", " ", text)
			val[field] = val[field] " " text
			piece[field, ++pieces[field]] = " "
			if (!code) uncode(text, field)
		}
		{
			sub(/\r$/, "")
			line = $0
			if (fence != "") {
				t = line; sub(/^[ \t]+/, "", t)
				n = run(t, fence)
				if (n >= flen && substr(t, n + 1) !~ /[^ \t]/ && indent(line) <= findent + 3) fence = ""
				if (section) append(line, 1)
				blank = 0
				next
			}
			if (line !~ /[^ \t]/) { if (!comment) blank = 1; next }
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
			# A line that was only a comment is neither text nor a blank line.
			if (line !~ /[^ \t]/) next
			t = line; sub(/^[ \t]+/, "", t)
			c = substr(t, 1, 1); n = run(t, c)
			opens = (c == "`" || c == "~") && n >= 3 && !(c == "`" && index(substr(t, n + 1), "`"))
			# After a blank line, only an indented line or a fence goes on
			# with a field.
			if (blank && line !~ /^[ \t]/ && !opens) field = ""
			blank = 0
			if (opens) {
				fence = c; flen = n; findent = indent(line)
				if (section) append(line, 1)
				next
			}
			# A heading: up to three spaces, then one to six #.
			if (line ~ /^ ? ? ?#+([ \t]|$)/) {
				h = t; level = 0
				while (substr(h, 1, 1) == "#") { h = substr(h, 2); level++ }
				if (level <= 6) {
					field = ""
					h = tolower(h); gsub(/[*_]/, "", h)
					sub(/[ \t#]+$/, "", h); sub(/[ \t]*:$/, "", h); sub(/^[ \t]+/, "", h)
					if (section && (level <= seclevel || level <= 2)) section = 0
					if (h == "testing") { section = 1; seclevel = level; seen = 1 }
					next
				}
			}
			if (!section) next
			# A label: an optional list marker and checkbox, then the field
			# name, bold or not, an optional note in brackets, and its colon.
			s = tolower(t); u = t
			sub(/^([-*+]|[0-9]+[.)])[ \t]+/, "", s); sub(/^([-*+]|[0-9]+[.)])[ \t]+/, "", u)
			sub(/^\[[ x]\][ \t]+/, "", s); sub(/^\[[ xX]\][ \t]+/, "", u)
			f = ""
			if (match(s, /^[*_]*fails without the fix[*_]*[ \t]*(\([^)]*\))?[ \t]*[*_]*:[*_]*/)) f = "fails"
			else if (match(s, /^[*_]*ran[*_]*[ \t]*(\([^)]*\))?[ \t]*[*_]*:[*_]*/)) f = "ran"
			if (f != "") {
				field = f; has[f] = 1
				# The text after the label, in its own case.
				append(substr(u, RLENGTH + 1), 0)
				next
			}
			if (line ~ /^([-*+]|[0-9]+[.)])([ \t]|$)/) { field = ""; next }
			append(line, 0)
		}
		END {
			if (seen) print "section"
			for (f in has) {
				printf "%s\037%s\037", f, val[f]
				for (i = 1; i <= pieces[f]; i++) printf "%s", piece[f, i]
				printf "\n"
			}
		}
	'
}

# judge LABEL TEXT PROSE: the field LABEL, which holds TEXT, and PROSE outside
# code.
judge() {
	local label=$1 text=$2 prose=$3 p lower
	for p in "${PLACEHOLDERS[@]}"; do
		if [[ "$prose" == *"$p"* ]]; then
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
	local body found section=0 fails="" ran="" fails_prose="" ran_prose="" has_fails=0 has_ran=0 key text prose
	body=$(cat "${1:-/dev/stdin}")
	found=$(printf '%s\n' "$body" | fields)
	while IFS=$'\037' read -r key text prose; do
		case "$key" in
		section) section=1 ;;
		fails) has_fails=1 fails=$text fails_prose=$prose ;;
		ran) has_ran=1 ran=$text ran_prose=$prose ;;
		esac
	done <<<"$found"

	if [ "$section" -eq 0 ]; then
		refuse "the body has no Testing section: add \"## Testing\" from .github/pull_request_template.md, with its fields \"Fails without the fix:\" and \"Ran:\" (.github/instructions/pr-opening.instructions.md, \"Verification evidence\")."
		return 1
	fi
	if [ "$has_fails" -eq 0 ]; then
		refuse "the Testing section has no \"Fails without the fix:\" field: add it from .github/pull_request_template.md."
	else
		judge "Fails without the fix" "$fails" "$fails_prose"
	fi
	if [ "$has_ran" -eq 0 ]; then
		refuse "the Testing section has no \"Ran:\" field: add it from .github/pull_request_template.md."
	else
		judge "Ran" "$ran" "$ran_prose"
	fi
	[ "$failures" -eq 0 ]
}

main "$@"
