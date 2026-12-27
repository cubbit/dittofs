package wire

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// An entry is a recorded divergence (RFC 20 §8.4): in one script, one field whose value is not
// the reference's because a rule of RFC 22 makes DittoFS differ. It excuses these two values
// alone, in each of the steps it names, and in each of them they must be there. The note says where
// the reference departs from the specification, or from Windows.
type entry struct {
	Script    string   `yaml:"script"`
	Steps     []string `yaml:"steps"`
	Field     string   `yaml:"field"` // from the step on: <message>/<field>
	Reference string   `yaml:"reference"`
	DittoFS   string   `yaml:"dittofs"`
	Rule      string   `yaml:"rule"`
	Note      string   `yaml:"note"`
}

// headingRE is a numbered heading of an RFC: a section, an appendix, or a section of one.
var headingRE = regexp.MustCompile(`(?m)^#+ (?:(\d+(?:\.\d+)*)\.? |Appendix ([A-Z]) |([A-Z]\.\d+) )`)

// rules are what an entry may cite: "RFC 22 §3.1" or "RFC 22 Appendix E.2" for each heading of
// rfc22, the text of that RFC.
func rules(rfc22 []byte) map[string]bool {
	rs := map[string]bool{}

	for _, h := range headingRE.FindAllSubmatch(rfc22, -1) {
		if section := string(h[1]); section != "" {
			rs["RFC 22 §"+section] = true
		} else {
			rs["RFC 22 Appendix "+string(h[2])+string(h[3])] = true
		}
	}

	return rs
}

// divergences reads the list of entries, each of which must be whole, cite a rule that exists and
// be the only one for its field.
func divergences(list, rfc22 []byte) ([]entry, error) {
	d := yaml.NewDecoder(bytes.NewReader(list))
	d.KnownFields(true)

	var es []entry
	if err := d.Decode(&es); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	known, fields := rules(rfc22), map[[3]string]bool{}

	for _, e := range es {
		var bad string

		switch {
		case e.Script == "" || len(e.Steps) == 0 || e.Field == "" || e.Reference == "" || e.DittoFS == "":
			bad = "it names no script, no step, no field or not both values"
		case e.Reference == e.DittoFS:
			bad = "its two values are the same"
		case !known[e.Rule]:
			bad = fmt.Sprintf("its rule %q is no section or appendix of RFC 22", e.Rule)
		}

		for _, step := range e.Steps {
			field := [3]string{e.Script, step, e.Field}
			if fields[field] {
				bad = "its field has another entry in " + step
			}

			fields[field] = true
		}

		if bad != "" {
			return nil, fmt.Errorf("the entry of %s for %s: %s", e.Script, e.Field, bad)
		}
	}

	return es, nil
}

// check is what is red in a script: those of its differences ds, in the order of its steps, that no
// entry excuses, and those that an entry says are there and are not. A step that was not sent is red
// unless an earlier red difference stops the script; one that an entry excuses never does, so it
// ends no script unseen.
func check(script string, ds []difference, es []entry) (red, stale []difference) {
	for _, e := range es {
		if e.Script != script {
			continue
		}

		for _, step := range e.Steps {
			stale = append(stale, difference{step + "/" + e.Field, e.Reference, e.DittoFS})
		}
	}

	for _, d := range ds {
		if i := slices.Index(stale, d); i >= 0 {
			stale = slices.Delete(stale, i, i+1)
			continue
		}

		if !d.unsent() || !slices.ContainsFunc(red, difference.stops) {
			red = append(red, d)
		}
	}

	return red, stale
}

// unsent reports whether d is a step that one side alone sent.
func (d difference) unsent() bool { return d.reference == unsent || d.dittofs == unsent }

// stops reports whether d can be why a later step was not sent: a final reply that has another
// status or did not come, a connection closed in its place, or a step not sent itself. A reply
// where the reference has none, as to a CANCEL, stops nothing.
//
// decision: it does not ask which step the later one took its value from, so a red reply also
// hides a step not sent for another reason, and a value missing from a reply that came, such as a
// FileId, hides none. The script is red either way, so nothing passes that should not. Overturned
// if a cause is ever missed behind another's.
func (d difference) stops() bool {
	_, what, _ := strings.Cut(d.path, "/")

	return d.unsent() || d.dittofs == closed || what == "reply/smb2.nt_status" ||
		(what == "reply" && d.reference != absent)
}

// rfc22 is the text of RFC 22.
func rfc22(t *testing.T) []byte {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "internals", "rfcs", "rfc-22-smb.md"))
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// recorded is the list of divergences.
func recorded(t *testing.T) []entry {
	t.Helper()

	list, err := os.ReadFile(filepath.Join("testdata", "divergences.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	es, err := divergences(list, rfc22(t))
	if err != nil {
		t.Fatal(err)
	}

	return es
}

// The list holds only whole entries that cite a rule of RFC 22, one for a field, each of a step of
// a script. Catches a divergence recorded with no decision behind it, a misspelt key that says
// nothing, two entries of which one is out of date, and one for a script or a step there is not,
// which no run would find.
func TestDivergences(t *testing.T) {
	steps := map[[2]string]bool{}

	for _, s := range catalogue {
		for _, p := range s.steps {
			steps[[2]string{s.name, p.name}] = true
		}
	}

	for _, e := range recorded(t) {
		for _, step := range e.Steps {
			if !steps[[2]string{e.Script, step}] {
				t.Errorf("the entry of %s for %s: there is no step %q", e.Script, e.Field, step)
			}
		}
	}

	rfc22 := rfc22(t)

	const entry = "- {script: info, steps: [a, b], field: reply/b, reference: x, dittofs: y, rule: %s}\n"

	for _, rule := range []string{"RFC 22 §18", "RFC 22 §9.2", "RFC 22 Appendix F", "RFC 22 Appendix E.2"} {
		if es, err := divergences(fmt.Appendf(nil, entry, rule), rfc22); err != nil || len(es) != 1 {
			t.Errorf("with the rule %s: %d entries, %v", rule, len(es), err)
		}
	}

	whole := fmt.Sprintf(entry, "RFC 22 §9.2")

	for name, c := range map[string]struct{ list, want string }{
		"a section there is not":  {fmt.Sprintf(entry, "RFC 22 §9.99"), "no section"},
		"another RFC's section":   {fmt.Sprintf(entry, "RFC 21 §9.2"), "no section"},
		"no rule":                 {strings.Replace(whole, ", rule: RFC 22 §9.2", "", 1), "no section"},
		"no step":                 {strings.Replace(whole, "steps: [a, b], ", "", 1), "no step"},
		"no value":                {strings.Replace(whole, "reference: x, ", "", 1), "not both values"},
		"one value":               {strings.Replace(whole, "dittofs: y", "dittofs: x", 1), "the same"},
		"an unknown key":          {strings.Replace(whole, "rule:", "why: so, rule:", 1), "why"},
		"two entries for a field": {whole + strings.Replace(whole, "[a, b], field: reply/b, reference: x", "[b, c], field: reply/b, reference: z", 1), "another entry in b"},
		"a step twice":            {strings.Replace(whole, "[a, b]", "[a, a]", 1), "another entry in a"},
	} {
		if _, err := divergences([]byte(c.list), rfc22); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error saying %q", name, err, c.want)
		}
	}
}

// An entry excuses the one difference it names, with its two values, in its steps of its script.
// Catches one that excuses more, by its field's start, by a wildcard, in another step or whatever
// the values, and one kept after its difference is gone from one of its steps.
func TestCheck(t *testing.T) {
	ds := []difference{{"a/reply/b", "x", "y"}, {"a/reply/b.c", "x", "y"}}
	first := entry{Script: "info", Steps: []string{"a"}, Field: "reply/b", Reference: "x", DittoFS: "y"}
	changed := func(change func(*entry)) entry {
		e := first
		change(&e)

		return e
	}

	for name, c := range map[string]struct {
		es    []entry
		red   []difference
		stale int
	}{
		"no entry":               {nil, ds, 0},
		"its entry":              {[]entry{first}, ds[1:], 0},
		"both":                   {[]entry{first, changed(func(e *entry) { e.Field = "reply/b.c" })}, nil, 0},
		"another script's":       {[]entry{changed(func(e *entry) { e.Script = "open" })}, ds, 0},
		"another value":          {[]entry{changed(func(e *entry) { e.DittoFS = "z" })}, ds, 1},
		"the start of its field": {[]entry{changed(func(e *entry) { e.Field = "reply" })}, ds, 1},
		"a wildcard":             {[]entry{changed(func(e *entry) { e.Field = "reply/*" })}, ds, 1},
		"a difference gone":      {[]entry{first, changed(func(e *entry) { e.Field = "reply/d" })}, ds[1:], 1},
		"gone from a step":       {[]entry{changed(func(e *entry) { e.Steps = []string{"a", "c"} })}, ds[1:], 1},
		"another step's":         {[]entry{changed(func(e *entry) { e.Steps = []string{"c"} })}, ds, 1},
	} {
		if red, stale := check("info", ds, c.es); !slices.Equal(red, c.red) || len(stale) != c.stale {
			t.Errorf("%s: red %+v and %d out of date, want %+v and %d", name, red, len(stale), c.red, c.stale)
		}
	}
}
