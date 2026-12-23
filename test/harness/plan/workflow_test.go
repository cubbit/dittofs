package plan

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	suiteIs = regexp.MustCompile(`\.suite == "([^"]+)"`)
	placeIs = regexp.MustCompile(`\.place == "([^"]+)"`)
	inList  = regexp.MustCompile(`IN\(\.(suite|name);([^)]*)\)`)
	quoted  = regexp.MustCompile(`"([^"]+)"`)
	stepRun = regexp.MustCompile(`"\$RUNNER_TEMP/dt" run ([a-z0-9./-]+) `)

	cron       = regexp.MustCompile(`(?m)^ +- cron: '([^']+)'`)
	weeklyCron = regexp.MustCompile(`(?m)^( +WEEKLY_CRON: )'([^']+)'`)
	scheduleIs = regexp.MustCompile(`github\.event\.schedule *[!=]= *'[^']*'`)
)

// reach is what tests.yml says about the plan's cells: the suites and cell
// names its plan filter keeps, those its skip leaves out on
// purpose, and the cells a step runs by name.
type reach struct {
	kept, skipped, stepped map[string]bool
}

func readWorkflow(t *testing.T) reach {
	t.Helper()
	b, err := os.ReadFile("../../../.github/workflows/tests.yml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	skip := strings.Index(s, `select((IN(.suite;`)
	keep := strings.Index(s, `select(.job or`)
	end := strings.Index(s[max(keep, 0):], `| .slug`)
	if skip < 0 || keep < skip || end < 0 {
		t.Fatal("tests.yml's plan filter no longer reads as its skip, then its keep, then .slug")
	}
	r := reach{kept: terms(s[keep : keep+end]), skipped: terms(s[skip:keep]), stepped: map[string]bool{}}
	for _, m := range stepRun.FindAllStringSubmatch(s, -1) {
		r.stepped[m[1]] = true
	}
	return r
}

// terms is the suites, places and cell names a part of the filter names, as
// "suite:NAME", "place:NAME" and "name:NAME".
func terms(part string) map[string]bool {
	out := map[string]bool{}
	for _, m := range suiteIs.FindAllStringSubmatch(part, -1) {
		out["suite:"+m[1]] = true
	}
	for _, m := range placeIs.FindAllStringSubmatch(part, -1) {
		out["place:"+m[1]] = true
	}
	for _, m := range inList.FindAllStringSubmatch(part, -1) {
		for _, q := range quoted.FindAllStringSubmatch(m[2], -1) {
			out[m[1]+":"+q[1]] = true
		}
	}
	return out
}

func (r reach) runs(c Cell) bool {
	return c.Job != "" || r.stepped[c.Name] ||
		r.kept["suite:"+c.Suite] || r.kept["name:"+c.Name] || r.skips(c)
}

// skips is whether the filter's skip leaves c out, by its suite, its name or
// its place.
func (r reach) skips(c Cell) bool {
	return r.skipped["suite:"+c.Suite] || r.skipped["name:"+c.Name] || r.skipped["place:"+c.Place]
}

// Every pr and merge cell reaches tests.yml: it names a job, the plan
// filter keeps it, a step runs it by name, or the filter's skip
// leaves it out on purpose. A cell none of these reach never runs at its
// tier, so a suite or option registered without a way into the workflow
// fails here rather than enforcing nothing.
func TestEveryTierCellReachesTheWorkflow(t *testing.T) {
	r := readWorkflow(t)
	for _, tier := range []string{"pr", "merge"} {
		cells, err := Plan("../../..", repo(t), tier, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cells {
			if !r.runs(c) {
				t.Errorf("%s cell %s: tests.yml gives it no job, its plan filter neither keeps nor skips it, and no step runs it", tier, c.Name)
			}
		}
	}
}

// No cell of the dedicated host reaches tests.yml's runners, at any tier:
// the workflow runs a cell it keeps on a runner named for its place, and no
// runner is named for the dedicated host, which runs its cells itself. The
// manual tier plans the scenarios' long runs in a cell of their own, so a
// skip by cell name misses it.
func TestNoDedicatedCellReachesARunner(t *testing.T) {
	r := readWorkflow(t)
	for _, tier := range []string{"pr", "merge", "nightly", "manual"} {
		cells, err := Plan("../../..", repo(t), tier, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cells {
			if c.Place == "dedicated" && !r.skips(c) {
				t.Errorf("%s cell %s is the dedicated host's, and tests.yml's skip does not leave it out", tier, c.Name)
			}
		}
	}
}

// weeklyCronDrift is what keeps tests.yml from telling its weekly run apart:
// no WEEKLY_CRON, a WEEKLY_CRON that none of its schedules' crons is, or an
// expression that compares github.event.schedule with a string of its own.
// on.schedule can't read env, so the weekly's cron is written twice, and a
// copy left behind would plan the weekly as a nightly, without a word.
func weeklyCronDrift(workflow string) error {
	m := weeklyCron.FindStringSubmatch(workflow)
	if m == nil {
		return fmt.Errorf("tests.yml sets no WEEKLY_CRON in its env")
	}
	var crons []string
	for _, c := range cron.FindAllStringSubmatch(workflow, -1) {
		crons = append(crons, c[1])
	}
	if !slices.Contains(crons, m[2]) {
		return fmt.Errorf("tests.yml's WEEKLY_CRON is %q, which none of its schedules' crons %q is", m[2], crons)
	}
	if lit := scheduleIs.FindString(workflow); lit != "" {
		return fmt.Errorf("tests.yml compares %s: compare with env.WEEKLY_CRON instead", lit)
	}
	return nil
}

// tests.yml's WEEKLY_CRON is one of its schedules' crons, and no expression
// names a cron of its own; a moved cron or a string beside it fails.
func TestWeeklyCronIsASchedule(t *testing.T) {
	b, err := os.ReadFile("../../../.github/workflows/tests.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(b)
	if err := weeklyCronDrift(workflow); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"env moved alone":   weeklyCron.ReplaceAllString(workflow, "${1}'0 3 * * 0'"),
		"cron moved alone":  strings.Replace(workflow, "- cron: '"+weeklyCron.FindStringSubmatch(workflow)[2], "- cron: '0 3 * * 0", 1),
		"env gone":          weeklyCron.ReplaceAllString(workflow, "${1}"),
		"string of its own": workflow + "\n    if: ${{ github.event.schedule != '0 3 * * 0' }}\n",
	} {
		if weeklyCronDrift(bad) == nil {
			t.Errorf("%s: tests.yml passes", name)
		}
	}
}
