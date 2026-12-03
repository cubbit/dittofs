# shellcheck shell=bash disable=SC2153 # CACHE, HERE and SCENARIOS come from setup.sh
# How setup.sh reports a scenario run: its times, one line in the terminal, the logs it keeps and
# its Slack messages. Sourced by setup.sh, which sets CACHE, HERE and SCENARIOS.
#
# Logs: a run that failed or was slow keeps its logs in CACHE/failed/<scenario>/ or
# CACHE/slow/<scenario>/ until the scenario passes at normal speed again. A normal pass leaves
# them in CACHE/run/ until the next run.
#
# Times: every run adds its times to CACHE/times/<scenario>.tsv, created by the first run: one row
# for the scenario, one for each of its lines that ran. A pass is slow when the scenario or one of
# its lines took more than twice its usual time (the median of its last 10 normal passes; slow
# ones do not count) and at least 10 s more.
#
# Runs: a run of several scenarios adds one row to CACHE/runs.tsv: when it started (epoch seconds),
# how many failed and how many ran. Its summary charts the failures of the last 30 days from it.
#
# Slack, through slack.sh: with a bot token (scope chat:write) in SLACK_DIR/slack-token and a
# channel ID in SLACK_DIR/slack-channel. SLACK_DIR is ~/.config/dittofs-scenarios, outside the
# cache, so no container sees them:
#   - a scenario's first failure is a message; a later failure at a different check replies in its
#     thread, and the pass that ends it replies there and shows in the channel too;
#   - its first slow pass is a message, and the pass back at normal speed replies in its thread;
#   - a run of several scenarios (setup.sh all) posts one message instead, puts all of the above in
#     its thread, and ends with a summary there, with the chart, that shows in the channel too;
#   - a failure that dt grades known, as it grades the system suite's (known.yaml lists the scenario
#     at the line it stopped at), is marked known, and only replies in a thread, the run's or the
#     scenario's own, so with neither, as on a single run's first failure, it posts nothing. A
#     failure whose grade, known or new, changed since its last graded run, which CACHE/failed/
#     <scenario>/grade keeps, posts as a change does, at the same check too: a known failure that is
#     new now shows in the channel. A run's summary counts the known failures apart, and when they
#     are all its failures, and no scenario passed again or turned slow, it stays in the thread.
#     Where dt can't grade, as without Go to build it or past SCENARIO_DT_TIMEOUT, every failure is
#     new, and what went wrong goes to stderr.
# SCENARIO_HOST names the machine in messages (default: the short hostname, or uname -n where there
# is no hostname command). SCENARIO_DT is the dt that grades (default: the checkout's
# test/harness/bin/dt), and SCENARIO_DT_TIMEOUT the seconds it may take for one failure (default
# 120, past a first build of dt that downloads its modules).

SLACK_DIR="${SLACK_DIR:-$HOME/.config/dittofs-scenarios}"
SCENARIO_DT="${SCENARIO_DT:-$HERE/../harness/bin/dt}"
SCENARIO_DT_TIMEOUT="${SCENARIO_DT_TIMEOUT:-120}"
# shellcheck source-path=SCRIPTDIR source=slack.sh
. "$HERE/lib/slack.sh"
TIMES="$CACHE/times"
RUNS="$CACHE/runs.tsv"
COMMIT="$(git -C "$HERE" rev-parse --short HEAD 2>/dev/null || echo unknown)"

# A run of several scenarios: its thread, how many have been reported, which failed (new, then
# known), how many were slow, and how many passed again or turned slow.
RUN_TS=""
RUN_DONE=0
RUN_SLOW=0
RUN_FAILED=()
RUN_KNOWN=()
RUN_CHANGED=0
RUN_START="$(date +%s)"

# times SCENARIO END: this run's times, one "<seconds><tab><what>" line each: the scenario first,
# then each of its lines that ran, e.g. "3.2<tab>line 12: dfsctl system drain-uploads". Each
# command is traced as "+ <epoch seconds> <line> <command>" and lasts until the next one starts;
# the last one lasts until END, when the run ended. A line that runs more than once, in a loop,
# gets its times added up. A line ending in & starts a background job, whose trace comes from the
# job and can land after the lines that follow: it gets no time of its own, and its trace moves
# no other line's. Only the one-line form is recognised: a background job written over several
# lines, or a line ending in "& # comment", is still timed like any other.
times() {
    awk -v scenario="$HERE/$1" -v end="$2" '
        BEGIN {
            while ((getline text <scenario) > 0) {
                n++
                if (text ~ /[^&]&[ \t]*$/ && text !~ /^[ \t]*#/) background[n] = 1
            }
            close(scenario)
            n = 0
        }
        /^\++ [0-9]+\.[0-9]+ [0-9]+ / {
            if ($3 in background) { took[$3] += 0; next }
            if (prev) took[line] += $2 - prev; else first = $2
            prev = $2
            line = $3
        }
        END {
            if (!prev) exit
            took[line] += end - prev
            printf "%.1f\tscenario\n", end - first
            while ((getline text <scenario) > 0) {
                n++
                sub(/^[ \t]+/, "", text)
                gsub(/\t/, " ", text)
                if (n in took && text !~ /^#/) printf "%.1f\tline %d: %s\n", took[n], n, substr(text, 1, 120)
            }
        }' "$CACHE/run/run.log"
}

# slower SCENARIO: compares this run's times with the scenario's record and prints the slow ones,
# e.g. "31.0 s (usually 3.1 s) line 12: dfsctl system drain-uploads".
slower() {
    test -f "$TIMES/${1%.sh}.tsv" || return 0
    awk -F'\t' '
        # The record (when, commit, result, seconds, what): the last 10 normal passes of each what.
        FNR == NR {
            if ($3 == "pass") last[$5, runs[$5]++ % 10] = $4 + 0
            next
        }
        # This run (seconds, what).
        $2 in runs {
            usual = median($2)
            if ($1 > 2 * usual && $1 - usual >= 10) printf "%.0f s (usually %.0f s) %s\n", $1, usual, $2
        }
        # The middle one of the last 10, sorted.
        function median(what,   n, i, j, t, sorted) {
            n = runs[what] < 10 ? runs[what] : 10
            for (i = 0; i < n; i++) {
                t = last[what, i]
                for (j = i; j > 0 && sorted[j - 1] > t; j--) sorted[j] = sorted[j - 1]
                sorted[j] = t
            }
            return sorted[int(n / 2)]
        }' "$TIMES/${1%.sh}.tsv" "$CACHE/run/times"
}

# record SCENARIO RESULT: adds this run's times to the scenario's record, created if it is missing.
record() {
    local FILE="$TIMES/${1%.sh}.tsv"
    mkdir -p "$TIMES"
    test -f "$FILE" || printf 'when\tcommit\tresult\tseconds\twhat\n' >"$FILE"
    awk -v OFS='\t' -v when="$(date '+%F %T')" -v commit="$COMMIT" -v result="$2" \
        '{ print when, commit, result, $0 }' "$CACHE/run/times" >>"$FILE"
}

# chart: the failures of the last 30 days' runs on a time axis, one character per 12 hours holding
# the last run in them: ▁ the fewest up to █ the most, blank no run. Prints "<fewest><tab><most><tab>
# <first run, epoch seconds><tab><characters><tab><chart>".
chart() {
    awk -F'\t' -v now="$(date +%s)" '
        $1 > now - 30 * 86400 {
            if (first == "") { first = $1; fewest = $2 }
            failed[int((now - $1) / 43200)] = $2
            if ($2 < fewest) fewest = $2
            if ($2 > most) most = $2
        }
        END {
            split("▁ ▂ ▃ ▄ ▅ ▆ ▇ █", bar, " ")
            for (s = int((now - first) / 43200); s >= 0; s--)
                out = out (s in failed ? bar[1 + int((failed[s] - fewest) * 7 / (most > fewest ? most - fewest : 1))] : " ")
            printf "%d\t%d\t%d\t%d\t%s\n", fewest, most, first, int((now - first) / 43200) + 1, out
        }' "$RUNS"
}

# grade SCENARIO STOP: prints the grade dt gives the scenario's failure that stopped at STOP, its
# FAIL line's "line N: <command>", which dt's message ends with: "known #1234" when an entry
# excuses it, else new. It prints nothing when nothing posts, and when dt can't grade, which it
# says on stderr, beside dt's own errors, so the failure posts as new.
# decision: at the nightly tier, which runs every scenario, as setup.sh all does.
grade() {
    local GRADE STATUS=0
    slack_on || return 0
    GRADE="$(timeout "$SCENARIO_DT_TIMEOUT" "$SCENARIO_DT" known grade --tier nightly system "$1" ": $2")" || STATUS=$?
    case "$STATUS:$GRADE" in
    0:?* | 1:new) echo "$GRADE" ;;
    124:*) echo "not graded: $1 posts as new, dt known grade took over $SCENARIO_DT_TIMEOUT s" >&2 ;;
    *) echo "not graded: $1 posts as new, dt known grade exited $STATUS" >&2 ;;
    esac
}

# report SCENARIO RESULT: reports a run whose log is CACHE/run/run.log. RESULT is pass or fail; a
# pass that was slow is reported as slow.
report() {
    local S="$1" RESULT="$2" LOG="$CACHE/run/run.log" FAILDIR="$CACHE/failed/$1" SLOWDIR="$CACHE/slow/$1"
    local TOOK SLOW="" FAIL_TS FAIL_AT SLOW_TS CONTEXT LAST LINE RAN OUT WHERE CHECK DETAILS T="" BROADCAST=yes
    local STOP GRADE FAIL_GRADE KNOWN="" REGRADED="" HEAD WHAT=failed TAIL TO SHOW=no TS
    local FAILED FEWEST MOST FIRST WIDTH BARS FROM
    # The run has just ended, so its last command ended now.
    times "$S" "${EPOCHREALTIME/,/.}" >"$CACHE/run/times"
    TOOK="$(awk -F'\t' '$2 == "scenario" { printf "%d", $1 }' "$CACHE/run/times")"
    test "$RESULT" = fail || SLOW="$(slower "$S")"
    test -z "$SLOW" || RESULT=slow
    record "$S" "$RESULT"
    FAIL_TS="$(cat "$FAILDIR/slack-ts" 2>/dev/null || true)"
    FAIL_AT="$(cat "$FAILDIR/where" 2>/dev/null || true)"
    FAIL_GRADE="$(cat "$FAILDIR/grade" 2>/dev/null || true)"
    SLOW_TS="$(cat "$SLOWDIR/slack-ts" 2>/dev/null || true)"
    CONTEXT="${SCENARIO_HOST:-$(hostname -s 2>/dev/null || uname -n)} · commit \`$COMMIT\` · $(date '+%F %T')"
    # In a run of several scenarios, every message goes to the run's thread (T).
    if test "${#SCENARIOS[@]}" -gt 1; then
        test -n "$RUN_TS" || RUN_TS="$(slack ":arrow_forward: *Scenario run: ${#SCENARIOS[@]} scenarios*
$CONTEXT")"
        T="$RUN_TS"
        BROADCAST=no
    fi

    case "$RESULT" in
    fail)
        # The failing command is the last one traced; its output follows it in the log.
        LAST="$(grep -an '^+' "$LOG" | tail -1 || true)"
        LINE="$(sed -nE 's/^[0-9]+:\++ [0-9.]+ ([0-9]+) .*/\1/p' <<<"$LAST")"
        RAN="$(sed -E 's/^[0-9]+:\++ ([0-9.]+ [0-9]+ )?//' <<<"$LAST")"
        OUT="$(tail -n +"$((${LAST%%:*} + 1))" "$LOG" | grep -v '^+' | head -3 | cut -c1-200 || true)"
        WHERE="setup.sh"
        test -z "$LINE" || WHERE="line $LINE: $(sed -n "${LINE}p" "$HERE/$S")"
        STOP="${LINE:+line $LINE: }${RAN:0:200}"
        echo "FAIL $S ($(date '+%F %T')), $STOP (logs: $FAILDIR/)"
        GRADE="$(grade "$S" "$STOP")"
        CHECK="${WHERE//\`/\'}"
        RAN="${RAN//\`/\'}"
        DETAILS="*Check:* \`${CHECK:0:300}\`
*Ran:* \`${RAN:0:300}\`"
        test -z "$OUT" || DETAILS="$DETAILS
*Output:* \`\`\`$OUT\`\`\`"
        DETAILS="$DETAILS
$CONTEXT · logs \`$FAILDIR/\`"
        HEAD=":x: *$S" TAIL="*" TO="${T:-$FAIL_TS}"
        case "$GRADE" in "" | new) ;; *) KNOWN="$GRADE" HEAD=":warning: *$S" TAIL=", $GRADE*" ;; esac
        # Its grade changed, known or new, since its last graded run.
        test -z "$GRADE" || test -z "$FAIL_GRADE" || test "${GRADE%% *}" = "${FAIL_GRADE%% *}" || REGRADED=yes
        # A known failure that is new now is news, as a first failure is: it shows in the channel.
        test -n "$KNOWN" || test -z "$REGRADED" || TAIL=", no longer known*" SHOW="$BROADCAST"
        if test ! -d "$FAILDIR"; then
            TO="$T"
        elif test "${WHERE#line *: }" != "${FAIL_AT#line *: }"; then
            # A check moves to another line when lines are added above it, so only its text counts.
            WHAT="now fails at a different check"
        elif test -z "$REGRADED"; then
            WHAT="" # a repeat posts nothing
        fi
        # A known failure only replies in a thread, the run's or its own.
        if test -n "$WHAT" && { test -z "$KNOWN" || test -n "$TO"; }; then
            TS="$(slack "$HEAD $WHAT$TAIL
$DETAILS" "$TO" "$SHOW")"
            # Its thread from now on: the run's, or this message's when it is at the top.
            test -n "$FAIL_TS" || FAIL_TS="${T:-$TS}"
        fi
        rm -rf "$FAILDIR"
        mv "$CACHE/run" "$FAILDIR"
        echo "$WHERE" >"$FAILDIR/where"
        test -z "$FAIL_TS" || echo "$FAIL_TS" >"$FAILDIR/slack-ts"
        # A run that wasn't graded keeps the last grade, for the next graded run to compare with.
        test -z "${GRADE:-$FAIL_GRADE}" || echo "${GRADE:-$FAIL_GRADE}" >"$FAILDIR/grade"
        ;;
    slow)
        echo "SLOW $S ($(date '+%F %T')): ${SLOW//$'\n'/; }"
        test -d "$SLOWDIR" || RUN_CHANGED=$((RUN_CHANGED + 1))
        test -d "$SLOWDIR" || SLOW_TS="$(slack ":warning: *$S passed but was slow*
${SLOW//\`/\'}
$CONTEXT · logs \`$SLOWDIR/\`" "$T")"
        test -z "$T" || test -d "$SLOWDIR" || SLOW_TS="$T"
        rm -rf "$SLOWDIR"
        mv "$CACHE/run" "$SLOWDIR"
        test -z "$SLOW_TS" || echo "$SLOW_TS" >"$SLOWDIR/slack-ts"
        ;;
    pass)
        test "${#SCENARIOS[@]}" -eq 1 || echo "PASS $S (${TOOK}s)"
        # decision: the pass back at normal speed is no change for the summary to show: no run
        # shows it in the channel, not even a single run, whose reply here is not broadcast.
        test -d "$SLOWDIR" && slack ":white_check_mark: *$S is back to normal speed*
$CONTEXT" "${T:-$SLOW_TS}" >/dev/null
        rm -rf "$SLOWDIR"
        ;;
    esac
    if test "$RESULT" != fail && test -d "$FAILDIR"; then
        RUN_CHANGED=$((RUN_CHANGED + 1))
        slack ":white_check_mark: *$S passes again*
$CONTEXT" "${T:-$FAIL_TS}" "$BROADCAST" >/dev/null
    fi
    test "$RESULT" = fail || rm -rf "$FAILDIR"

    # After the last scenario of a run of several: the summary, in the thread and in the channel, or
    # in the thread alone when nothing new happened.
    RUN_DONE=$((RUN_DONE + 1))
    test "$RESULT" != fail || test -n "$KNOWN" || RUN_FAILED+=("${S%.sh}")
    test -z "$KNOWN" || RUN_KNOWN+=("${S%.sh}")
    test "$RESULT" != slow || RUN_SLOW=$((RUN_SLOW + 1))
    test -n "$T" && test "$RUN_DONE" -eq "${#SCENARIOS[@]}" || return 0
    TOOK=$(($(date +%s) - RUN_START))
    FAILED=$((${#RUN_FAILED[@]} + ${#RUN_KNOWN[@]}))
    BROADCAST=yes
    if test "${#RUN_FAILED[@]}" -gt 0; then
        LINE=":x: *Scenario run: $FAILED of $RUN_DONE failed*"
        test "${#RUN_KNOWN[@]}" -eq 0 || LINE=":x: *Scenario run: $FAILED of $RUN_DONE failed, ${#RUN_KNOWN[@]} known*"
    elif test "$FAILED" -gt 0; then
        # Every failure was known: nothing new happened unless a scenario passed again or turned slow.
        LINE=":warning: *Scenario run: $FAILED of $RUN_DONE failed, all known*"
        test "$RUN_CHANGED" -gt 0 || BROADCAST=no
    elif test "$RUN_SLOW" -gt 0; then
        LINE=":warning: *Scenario run: all $RUN_DONE passed, $RUN_SLOW slow*"
    else
        LINE=":white_check_mark: *Scenario run: all $RUN_DONE passed*"
    fi
    DETAILS="*Passed:* $((RUN_DONE - FAILED - RUN_SLOW)), *slow:* $RUN_SLOW, *failed:* $FAILED, in $((TOOK / 60)) min $((TOOK % 60)) s"
    test "${#RUN_FAILED[@]}" -eq 0 || DETAILS="$DETAILS
*Failed:* ${RUN_FAILED[*]}"
    test "${#RUN_KNOWN[@]}" -eq 0 || DETAILS="$DETAILS
*Known:* ${RUN_KNOWN[*]}"
    printf '%s\t%s\t%s\n' "$RUN_START" "$FAILED" "$RUN_DONE" >>"$RUNS"
    IFS=$'\t' read -r FEWEST MOST FIRST WIDTH BARS < <(chart)
    FROM="$(date -d "@$FIRST" '+%-d %b')"
    # The first run's date under the chart's start, today's under its end.
    DETAILS="$DETAILS
*Failed per run* (▁ $FEWEST to █ $MOST, now $FAILED)
\`\`\`$BARS
$FROM$(printf '%*s' $((WIDTH > ${#FROM} + 7 ? WIDTH - ${#FROM} : 7)) "$(date '+%-d %b')")\`\`\`"
    slack "$LINE
$DETAILS
$CONTEXT" "$T" "$BROADCAST" >/dev/null
}
