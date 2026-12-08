package nfswire

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// The two values a side takes that are not a label: present, that side has
// lines under the entry's field and the other none, a subtree no label
// names; absent, that side has no line under it.
const (
	sidePresent = "present"
	sideAbsent  = "absent"
)

// The diff's two sides, as a unified diff of the reference's skeleton
// against DittoFS's marks them.
const (
	signReference = '-'
	signDittoFS   = '+'
)

var (
	// labelRE is a label as normalize.py keeps it: tshark's display text
	// cut after its first NAME (n).
	labelRE = regexp.MustCompile(`^[^=/]+ \(\d+\)$`)
	// ruleRE is the RFC 21 section an entry cites as the rule that makes
	// DittoFS differ.
	ruleRE = regexp.MustCompile(`^RFC 21 §\d+(\.\d+)*$`)
)

// entry is one recorded divergence: in the script, the lines under the
// skeleton path field differ, the reference's side by reference's value
// and DittoFS's by dittofs', because the RFC 21 rule makes DittoFS differ.
// note says why, and where the reference departs from the specification.
type entry struct {
	Script    string `yaml:"script"`
	Field     string `yaml:"field"`
	Reference string `yaml:"reference"`
	DittoFS   string `yaml:"dittofs"`
	Rule      string `yaml:"rule"`
	Note      string `yaml:"note"`
}

// String names the entry in a failure: its script and field.
func (e entry) String() string { return e.Script + " " + e.Field }

// valid refuses an entry the list must not hold: one missing its script,
// field, either side or its rule, a rule that is not an RFC 21 section, a
// side that is neither a label, present nor absent, both sides present or
// both absent, or a field holding no labelled element with a label for a
// side. Such a field may sit above every operation, attribute and reply, so
// it excuses its own line alone (excuse), which only present or absent can
// say.
func (e entry) valid() error {
	switch {
	case e.Script == "":
		return errors.New("names no script")
	case e.Field == "":
		return errors.New("names no field")
	case e.Rule == "":
		return errors.New("cites no rule")
	case !ruleRE.MatchString(e.Rule):
		return fmt.Errorf("rule %q is not an RFC 21 section", e.Rule)
	case !e.labelled() && (!plainSide(e.Reference) || !plainSide(e.DittoFS)):
		return fmt.Errorf("field %q holds no labelled element: it may be above every operation, attribute and reply, so only present or absent excuse it, its own line alone", e.Field)
	case e.Reference == e.DittoFS && (e.Reference == sidePresent || e.Reference == sideAbsent):
		return fmt.Errorf("both sides are %s", e.Reference)
	}
	for _, v := range []string{e.Reference, e.DittoFS} {
		if v != sidePresent && v != sideAbsent && !labelRE.MatchString(v) {
			return fmt.Errorf("side %q is neither a label, %s nor %s", v, sidePresent, sideAbsent)
		}
	}

	return nil
}

// labelled reports whether the entry's field holds a labelled element.
func (e entry) labelled() bool { return strings.Contains(e.Field, "=") }

// plainSide reports whether v is present or absent, not a label.
func plainSide(v string) bool { return v == sidePresent || v == sideAbsent }

// side is the entry's value for the side sign marks.
func (e entry) side(sign byte) string {
	if sign == signReference {
		return e.Reference
	}

	return e.DittoFS
}

// under reports whether path is the entry's field or below it.
func (e entry) under(path string) bool {
	return path == e.Field || strings.HasPrefix(path, e.Field+"/")
}

// compoundStatus is the compound status line a label side v excuses for
// an entry on an NFSv4 operation's path, or "" for any other entry: a
// compound's status is that of its last operation run, and the script's
// compound holds the entry's operation last.
func (e entry) compoundStatus(v string) string {
	if v == sidePresent || v == sideAbsent || !strings.Contains(e.Field, "/nfs.opcode=") {
		return ""
	}

	return "nfs/nfs.status=" + v
}

// excuse is whether e excuses path on the side v, and whether that line
// shows e's difference, holding e.
//
// decision: an entry excuses its field's whole subtree on a present side,
// and every unlabelled line under it on a labelled side, in its one
// script. A status that changes a reply's shape, a reply that never comes
// and an attribute one side fills all need that much, since the result
// fields of an OK reply, a reply's RPC fields and a location's fields
// carry no label. A labelled line is excused only when it ends in its own
// side's label, so a second status of the same operation still fails.
// Withdraw the subtree excuse if an entry is found masking a second
// difference of its operation in its script.
//
// decision: a field holding no labelled element, NFSv3's flat fields such
// as a wcc_attr's size, excuses that one line on a present side and nothing
// below it, since the skeleton gives an NFSv3 reply no path of its own to
// scope a subtree by. Withdraw it once each NFSv3 reply has a labelled path.
func (e entry) excuse(path, v string) (excused, holds bool) {
	if cs := e.compoundStatus(v); cs != "" && path == cs {
		return true, true
	}
	if !e.labelled() {
		ok := path == e.Field && v == sidePresent
		return ok, ok
	}
	if !e.under(path) {
		return false, false
	}
	switch v {
	case sidePresent:
		return true, true
	case sideAbsent:
		return false, false
	}
	last := path[strings.LastIndexByte(path, '/')+1:]
	_, label, labelled := strings.Cut(last, "=")
	switch {
	case labelled && label == v:
		return true, true
	case !labelled:
		return true, false
	default:
		return false, false
	}
}

// check reads diff, the unified diff of script's reference skeleton
// against DittoFS's, against entries: it answers every line no entry of
// script excuses, its sign kept, and every entry of script no line of the
// diff holds, whose difference is gone. An entry of another script
// excuses nothing and is not checked.
func check(script string, diff []byte, entries []entry) (unexcused []string, stale []entry) {
	var mine []entry
	for _, e := range entries {
		if e.Script == script {
			mine = append(mine, e)
		}
	}
	held := make([]bool, len(mine))
	sc := bufio.NewScanner(bytes.NewReader(diff))
	for sc.Scan() {
		line := sc.Text()
		if line == "" || (line[0] != signReference && line[0] != signDittoFS) ||
			strings.HasPrefix(line, "---") || strings.HasPrefix(line, "+++") {
			continue
		}
		sign, path := line[0], line[1:]
		excused := false
		for i, e := range mine {
			ex, holds := e.excuse(path, e.side(sign))
			excused = excused || ex
			held[i] = held[i] || holds
		}
		if !excused {
			unexcused = append(unexcused, line)
		}
	}
	for i, e := range mine {
		if !held[i] {
			stale = append(stale, e)
		}
	}

	return unexcused, stale
}
