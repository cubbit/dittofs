#!/usr/bin/env bash
# Tests for slack-thread.sh: the conformance score's Slack thread. Every
# decision is a function of its arguments or stdin, judged here in tables.
# deliver takes the command that carries out a step, and runs here with each
# step's answer given as data. Nothing runs curl or reaches Slack.
#
# Usage: .github/scripts/slack-thread_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/slack-thread.sh"
# shellcheck source=slack-thread.sh source-path=SCRIPTDIR
source "$SCRIPT"
set +e
FAILURES=0
WORK=$(mktemp -d)
NONE=$(mktemp -d)
trap 'rm -rf "$WORK" "$NONE"' EXIT

ok()     { echo "ok: $1"; }
fail()   { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }
same()   { if [ "$2" = "$3" ]; then ok "$1"; else fail "$1: got [$2], want [$3]"; fi; }
contains() { case "$2" in *"$3"*) ok "$1" ;; *) fail "$1: [$2] lacks [$3]" ;; esac; }
lacks()  { case "$2" in *"$3"*) fail "$1: [$2] has [$3]" ;; *) ok "$1" ;; esac; }
status() { "$@" >/dev/null 2>&1; echo $?; }

# endpoint: Slack's API or a loopback test server, and nothing else.
same "endpoint accepts Slack's API" "$(endpoint https://slack.com/api)" '=https'
same "endpoint accepts Slack's API with a trailing slash" "$(endpoint https://slack.com/api/)" '=https'
same "endpoint accepts a loopback test server" "$(endpoint http://127.0.0.1:8080)" '=http'
same "endpoint accepts a loopback server with a path" "$(endpoint http://127.0.0.1:8080/x)" '=http'
same "endpoint refuses another host" "$(status endpoint https://evil.example)" 1
same "endpoint refuses a loopback look-alike" "$(status endpoint http://127.0.0.1:1@evil.example)" 1
same "endpoint refuses loopback without a port" "$(status endpoint http://127.0.0.1)" 1

# valid_token, valid_channel and usable_link.
same "valid_token takes a bot token" "$(status valid_token xoxb-test)" 0
same "valid_token takes a rotating token" "$(status valid_token xoxe.xoxb-1-abc)" 0
same "valid_token refuses a malformed token" "$(status valid_token 'not a token')" 1
same "valid_channel takes a channel id" "$(status valid_channel C0123456789)" 0
same "valid_channel takes a group id" "$(status valid_channel G12345678)" 0
same "valid_channel refuses a non-id" "$(status valid_channel not-a-channel)" 1
same "trim strips surrounding whitespace" "$(trim ' C0123456789 ')" C0123456789
same "usable_link takes https" "$(status usable_link 'https://x/a?b=1&c=2')" 0
same "usable_link takes http" "$(status usable_link http://x/y)" 0
same "usable_link refuses javascript" "$(status usable_link 'javascript:alert(1)')" 1
same "usable_link refuses whitespace" "$(status usable_link 'https://x y')" 1

# reason: Slack's error code only, never the raw answer.
same "reason reads an error" "$(reason '{"ok":false,"error":"channel_not_found"}')" channel_not_found
same "reason of nothing says no answer" "$(reason '')" "no answer"
same "reason of non-JSON says no answer" "$(reason 'not json')" "no answer"
same "reason of an answer without error says no answer" "$(reason '{"ok":false}')" "no answer"
sanitised=$(reason '{"error":"xoxb-test<bad> & more"}')
lacks "reason never prints a token" "$sanitised" "xoxb-test"
same "reason keeps only letters, digits and underscores" "$sanitised" "xoxbtestbadmore"

# accepted and posted_ts.
same "accepted takes ok true" "$(status accepted '{"ok":true}')" 0
same "accepted refuses ok false" "$(status accepted '{"ok":false}')" 1
same "accepted refuses empty" "$(if accepted ''; then echo accepted; else echo refused; fi)" refused
same "accepted refuses non-JSON" "$(if accepted 'not json'; then echo accepted; else echo refused; fi)" refused
same "posted_ts reads the timestamp" "$(posted_ts '{"ok":true,"ts":"111.222"}')" 111.222
same "posted_ts ignores a refused answer" "$(posted_ts '{"ok":false,"ts":"111.222"}')" ""
same "posted_ts ignores an answer without ts" "$(posted_ts '{"ok":true}')" ""
same "posted_ts ignores empty" "$(posted_ts '')" ""

# payload builders.
p=$(title_payload C0123456789 'Conformance score: "a"')
same "title payload carries the channel" "$(jq -r .channel <<<"$p")" C0123456789
same "title payload carries the text" "$(jq -r .text <<<"$p")" 'Conformance score: "a"'
same "title payload turns previews off" "$(jq -r '.unfurl_links == false and .unfurl_media == false' <<<"$p")" true
same "title payload has no thread_ts or blocks" "$(jq -r 'has("thread_ts") or has("blocks")' <<<"$p")" false

text=$(printf 'line "one"\nline <two> & three')
p=$(reply_payload C0123456789 "$text" 111.222)
same "reply payload threads on the title" "$(jq -r .thread_ts <<<"$p")" 111.222
same "reply payload keeps text unchanged" "$(jq -r .text <<<"$p")" "$text"
same "reply payload without blocks has none" "$(jq -r 'has("blocks")' <<<"$p")" false
blocks='[{"type":"table","rows":[]}]'
p=$(reply_payload C0123456789 "$text" 111.222 "$blocks")
same "reply payload with blocks threads on the title" "$(jq -r .thread_ts <<<"$p")" 111.222
same "reply payload carries blocks" "$(jq -c .blocks <<<"$p")" "$blocks"

p=$(update_payload C0123456789 111.222 'Conformance score: t' 'https://x?a=1&b=2')
contains "update payload marks the title" "$(jq -r .text <<<"$p")" "the report did not post"
contains "update payload escapes & in the link" "$(jq -r .text <<<"$p")" 'a=1&amp;b=2'
p=$(update_payload C0123456789 111.222 'Conformance score: t' '')
same "update payload without a link closes the note" "$(jq -r .text <<<"$p")" "Conformance score: t (the report did not post)"

# slack SPEC METHOD STEP: deliver's DO. SPEC is a JSON object mapping title,
# tables, reply and update to Slack's answer for that step, so each step's
# outcome is given as data.
slack() {
	local spec=$1 step=$3
	cat >/dev/null
	jq -r --arg step "$step" '.[$step] // empty' <<<"$spec"
}

# deliver_with SPEC [BLOCKS]: runs deliver with BLOCKS, the answers from SPEC,
# and prints its output and exit status.
deliver_with() {
	local spec=$1 blocks=${2:-}
	local out st
	out=$(deliver C0123456789 'Conformance score: t' 'NFS conformance: 90.0%' "$blocks" 'https://x' slack "$spec" 2>&1)
	st=$?
	printf '%s\nexit %d' "$out" "$st"
}

ok_answers='{"title":"{\"ok\":true,\"ts\":\"111.222\"}","tables":"{\"ok\":true}","reply":"{\"ok\":true}","update":"{\"ok\":true}"}'
blocks='[{"type":"table","rows":[]}]'

out=$(deliver_with "$ok_answers" "$blocks")
contains "a good score holds the title" "$out" "title: held"
contains "a good score holds the tables" "$out" "tables: held"
lacks "a good score does not retry as text" "$out" "reply: held"
lacks "a good score warns nothing" "$out" "::warning::"
contains "a good score exits 0" "$out" "exit 0"

out=$(deliver_with '{"title":"{\"ok\":false,\"error\":\"refused\"}"}' "$blocks")
contains "a refused title is refused" "$out" "title: refused"
contains "a refused title warns with the reason" "$out" "did not accept the conformance score's title: refused"
lacks "a refused title posts no reply" "$out" "tables:"
contains "a refused title exits 0" "$out" "exit 0"

for answer in '' 'not json'; do
	spec=$(jq -nc --arg a "$answer" '{title: $a}')
	out=$(deliver_with "$spec")
	contains "an empty or non-JSON title answer names no answer ($answer)" "$out" "conformance score's title: no answer"
	contains "an empty or non-JSON title answer is refused ($answer)" "$out" "title: refused"
	lacks "an empty or non-JSON title answer posts no reply ($answer)" "$out" "reply: held"
done

out=$(deliver_with '{"title":"{\"ok\":true,\"ts\":\"111.222\"}","tables":"{\"ok\":false,\"error\":\"refused\"}","reply":"{\"ok\":true}"}' "$blocks")
contains "refused tables retry as text" "$out" "tables: refused"
contains "refused tables warn with the reason" "$out" "tables: refused; retrying as text"
contains "the plain text reply holds" "$out" "reply: held"
lacks "refused tables do not warn about a missing reply" "$out" "thread reply:"

out=$(deliver_with '{"title":"{\"ok\":true,\"ts\":\"111.222\"}","reply":"{\"ok\":false,\"error\":\"refused\"}","update":"{\"ok\":true}"}')
contains "a refused reply is refused" "$out" "reply: refused"
contains "a refused reply warns with the reason" "$out" "thread reply: refused"
contains "a refused reply updates the title" "$out" "update: held"
contains "a refused reply exits 0" "$out" "exit 0"

out=$(deliver_with '{"title":"{\"ok\":true,\"ts\":\"111.222\"}","reply":"","update":"{\"ok\":true}"}')
contains "an empty reply answer names no answer" "$out" "thread reply: no answer"

out=$(deliver_with '{"title":"{\"ok\":true,\"ts\":\"111.222\"}","reply":"{\"ok\":false}","update":"{\"ok\":false,\"error\":\"refused\"}"}')
contains "a failed update warns" "$out" "did not mark the conformance score's title as without a report: refused"
contains "a failed update exits 0" "$out" "exit 0"

# The modes. Off or malformed inputs end green without running any command, so
# with nothing on PATH the script still ends well.
same "no token posts nothing and says so" \
	"$(env -u SLACK_API -u SLACK_BOT_TOKEN PATH="$NONE" SLACK_CHANNEL_ID=C0123456789 "$BASH" "$SCRIPT" "$WORK/no-such-file" 2>&1) :: $?" \
	"::notice::SLACK_BOT_TOKEN or SLACK_CHANNEL_ID is not set; not posting the conformance score :: 0"
same "a bad channel warns and exits 0" \
	"$(env -u SLACK_API PATH="$NONE" SLACK_BOT_TOKEN=xoxb-test SLACK_CHANNEL_ID=not-a-channel "$BASH" "$SCRIPT" "$WORK/no-such-file" 2>&1) :: $?" \
	"::warning::SLACK_CHANNEL_ID is not a channel ID :: 0"
same "a malformed token warns and exits 0" \
	"$(env -u SLACK_API PATH="$NONE" SLACK_BOT_TOKEN='not a token' SLACK_CHANNEL_ID=C0123456789 "$BASH" "$SCRIPT" "$WORK/no-such-file" 2>&1) :: $?" \
	"::warning::SLACK_BOT_TOKEN is not a bot token :: 0"
same "no file warns usage and exits 0" \
	"$(env -u SLACK_API PATH="$NONE" SLACK_BOT_TOKEN=xoxb-test SLACK_CHANNEL_ID=C0123456789 "$BASH" "$SCRIPT" 2>&1) :: $?" \
	"::warning::usage: $SCRIPT FILE :: 0"
same "a foreign API host warns and exits 0" \
	"$(env PATH="$NONE" SLACK_API=https://evil.example SLACK_BOT_TOKEN=xoxb-test SLACK_CHANNEL_ID=C0123456789 "$BASH" "$SCRIPT" "$WORK/no-such-file" 2>&1) :: $?" \
	"::warning::SLACK_API must be https://slack.com/api or a loopback test :: 0"
same "a loopback look-alike warns and exits 0" \
	"$(env PATH="$NONE" SLACK_API='http://127.0.0.1:1@evil.example' SLACK_BOT_TOKEN=xoxb-test SLACK_CHANNEL_ID=C0123456789 "$BASH" "$SCRIPT" "$WORK/no-such-file" 2>&1) :: $?" \
	"::warning::SLACK_API must be https://slack.com/api or a loopback test :: 0"

# A bad score file warns without posting; the token is never printed.
printf '{"text":"x"}\n' >"$WORK/bad.json"
out=$(env -u SLACK_API PATH="$PATH" SLACK_BOT_TOKEN=xoxb-test SLACK_CHANNEL_ID=C0123456789 "$BASH" "$SCRIPT" "$WORK/bad.json" 2>&1)
contains "a file without a title warns" "$out" "is not a slack-thread score"
lacks "the token is not printed" "$out" "xoxb-test"

if [ "$FAILURES" -ne 0 ]; then
	echo "$FAILURES failed"
	exit 1
fi
echo "all passed"
