# Checks a plan's estimate. Only a TOTAL line means it is sound; every other line is a
# defect to fix. Usage: awk -f plan-check.awk <plan>
#
# Every `### Epic <k> — <title>` heading in §5 holds one `**Epic <k> estimate: <n> subtasks,
# <d> man-days.**` or `**Epic <k> estimate: planned after S<m>.**`, with <d> a multiple of
# 0.25. §2's table has `#`, `Subtasks` and `Man-days` columns, one row per epic and one
# `**Total**` row, and is followed by one `**Plan estimate: <n> subtasks, <d> man-days.**`,
# ending `, not counting epic <k>, …` when some epic is planned after. Reported: a malformed
# estimate line (`21,5`, `~20`, indented, bulleted, a missing word); a heading with no
# estimate line or two; an estimate line with no heading or under another epic's; a
# duplicate heading; a §2 table with no such columns, no total row or two, a total that is
# not plain numbers or differs from the sum; an epic with no §2 row, a second row, a row
# with no §5 heading, or a row whose figures differ from its §5 line or that holds a figure
# for an epic planned after; a missing or second plan line, one that differs from the sum,
# or whose "not counting" clause does not name exactly the epics planned after. An epic id
# is a number with an optional letter (7, 7a), for the parts of a split epic. The planned
# after form is read for plans already merged; a new plan gives every epic a figure.
/^## /                                   { in2 = ($0 ~ /^## 2\./); in5 = ($0 ~ /^## 5\./); cur = "" }
in2 && /^\|/ {
  nc2 = split($0, cell, "|")
  if (!sc) {
    for (i = 1; i <= nc2; i++) { t = cell[i]; gsub(/^ +| +$/, "", t)
      if (t == "#") ic = i; if (t == "Subtasks") sc = i; if (t == "Man-days") mc = i }
  } else if ($0 ~ /\*\*Total\*\*/) {
    if (trow++) print "a second total row in §2, line " NR
    else { tn = cell[sc]; td = cell[mc]; gsub(/[ *]/, "", tn); gsub(/[ *]/, "", td); tline = NR }
  } else if (ic) {
    id = cell[ic]; gsub(/[ *]/, "", id); sub(/^E/, "", id)
    if (match(id, /^[0-9]+[a-z]?/)) { id = substr(id, 1, RLENGTH)
      if (id in rown) print "a second §2 row for epic " id ", line " NR
      rown[id] = cell[sc]; rowd[id] = cell[mc]; gsub(/[ *]/, "", rown[id]); gsub(/[ *]/, "", rowd[id]); rowl[id] = NR
    }
  }
}
in5 && /^### /                           { cur = "" }
in5 && /^### Epic [0-9]+[a-z]? /               { cur = $3; head[$3]++; order[++k] = $3
                                           if (head[$3] > 1) print "duplicate heading for epic " $3 }
/(Epic [0-9]+[a-z]?|Plan) estimate:/ {
  if ($0 ~ /^\*\*Epic [0-9]+[a-z]? estimate: [0-9]+ subtasks, [0-9]+(\.(25|5|75))? man-days\.\*\*$/) {
    est[$2]++; n += $4; d += $6; en[$2] = $4; ed[$2] = $6
    if ($2 != cur) print "estimate line for epic " $2 " (line " NR ") sits under " (cur == "" ? "no epic heading" : "epic " cur)
  } else if ($0 ~ /^\*\*Epic [0-9]+[a-z]? estimate: planned after S[0-9]+[a-z]?\.\*\*$/) {
    est[$2]++; later[$2] = 1; nl++
    if ($2 != cur) print "estimate line for epic " $2 " (line " NR ") sits under " (cur == "" ? "no epic heading" : "epic " cur)
  } else if ($0 ~ /^\*\*Plan estimate: [0-9]+ subtasks, [0-9]+(\.(25|5|75))? man-days(, not counting epics? [0-9]+[a-z]?((, | and )[0-9]+[a-z]?)*)?\.\*\*$/) {
    if (seen++) { print "a second plan estimate line, line " NR; next }
    pn = $3; pd = $5
    clause = $0; sub(/^.*man-days/, "", clause)
    while (match(clause, /[0-9]+[a-z]?/)) { listed[substr(clause, RSTART, RLENGTH)] = 1; clause = substr(clause, RSTART + RLENGTH) }
  } else print "malformed, line " NR ": " $0
}
END {
  for (i = 1; i <= k; i++) if (est[order[i]] != 1) print "epic " order[i] ": " est[order[i]] + 0 " estimate lines"
  for (id in est) if (!(id in head)) print "estimate line for epic " id " has no ### heading in §5"
  printf "TOTAL %d subtasks, %g man-days", n, d
  sep = ", not counting epic"; for (i = 1; i <= k; i++) if (order[i] in later) { printf "%s %s", sep, order[i]; sep = "," }
  print ""
  if (!sc || !mc) print "no Subtasks and Man-days columns in the §2 table"
  else if (!trow) print "no **Total** row in the §2 table"
  else if (tn !~ /^[0-9]+$/ || td !~ /^[0-9]+(\.(25|5|75))?$/) print "§2 total row, line " tline ", is not plain numbers: " tn " subtasks, " td " man-days"
  else if (tn + 0 != n || td + 0 != d) printf "§2 total row says %d subtasks, %g man-days\n", tn, td
  if (ic && sc && mc) for (i = 1; i <= k; i++) {
    id = order[i]
    if (!(id in rown)) { print "epic " id " has no row in the §2 table"; continue }
    if (id in later) { if (rown[id] ~ /^[0-9]/ || rowd[id] ~ /^[0-9]/) print "§2 row for epic " id ", line " rowl[id] ", has a figure, but §5 says planned after"; continue }
    if (!(id in en)) continue
    if (rown[id] != en[id] || rowd[id] + 0 != ed[id] + 0 || rowd[id] !~ /^[0-9]+(\.(25|5|75))?$/)
      print "§2 row for epic " id ", line " rowl[id] ", says " rown[id] " subtasks, " rowd[id] " man-days; §5 says " en[id] ", " ed[id]
  }
  for (id in rown) if (!(id in head)) print "§2 row for epic " id " has no ### heading in §5"
  if (!seen) { print "no plan estimate line in §2"; exit }
  if (pn != n || pd != d) printf "plan line says %d subtasks, %g man-days\n", pn, pd
  for (id in later) if (!(id in listed)) print "plan line does not name epic " id " as not counted"
  for (id in listed) if (!(id in later)) print "plan line names epic " id ", which has a figure"
}
