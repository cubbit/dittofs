package history

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/cubbit/dittofs/test/harness/deadcode"
	"github.com/cubbit/dittofs/test/harness/report"
)

// nightlyChecks are the non-conformance nightly suites reported in the score
// thread, in the order they are shown.
var nightlyChecks = []string{"deadcode", "lint-extra"}

const (
	lintExtraStaleMarker   = "a baseline rule matches nothing"
	lintExtraFindingMarker = "G115:"
)

// Check is one nightly non-conformance check's result in a report.
type Check struct {
	Name   string `json:"name"`
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
}

// checksFromCells collects the nightly check cells, including planned cells
// no run wrote.
func checksFromCells(cells []report.Cell) []Check {
	at := map[string]report.Cell{}
	for _, c := range cells {
		at[c.Name] = c
	}
	var checks []Check
	for _, name := range nightlyChecks {
		c, ok := at[name]
		if !ok {
			continue
		}
		result := c.Result
		if result == "" {
			result = report.NotRun
		}
		checks = append(checks, Check{Name: name, Result: result})
	}
	return checks
}

// SetCheckDetail sets the failure detail of a nightly check, when known.
func (r *Report) SetCheckDetail(name, detail string) {
	if detail == "" {
		return
	}
	for i := range r.Checks {
		if r.Checks[i].Name == name {
			r.Checks[i].Detail = detail
			return
		}
	}
}

// ClassifyCheck names why a failed nightly check failed from its log. It
// returns "" when the log does not say.
func ClassifyCheck(name string, log []byte) string {
	switch name {
	case "deadcode":
		added, stale := deadcode.Classify(log)
		var parts []string
		if added > 0 {
			parts = append(parts, count(added, "new finding", "new findings"))
		}
		if stale > 0 {
			parts = append(parts, count(stale, "stale baseline entry", "stale baseline entries"))
		}
		return strings.Join(parts, ", ")
	case "lint-extra":
		if bytes.Contains(log, []byte(lintExtraStaleMarker)) {
			return "stale baseline rule"
		}
		if bytes.Contains(log, []byte(lintExtraFindingMarker)) {
			return "new G115 findings"
		}
		return ""
	}
	return ""
}

func count(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return strconv.Itoa(n) + " " + plural
}

// checkLine is one nightly check rendered for Slack and Markdown.
func (c Check) checkLine() string {
	s := checkIcon(c.Result) + " " + c.Name + ": " + c.Result
	if c.Detail != "" {
		s += " (" + c.Detail + ")"
	}
	return s
}

func checkIcon(result string) string {
	switch result {
	case report.Passed:
		return ":white_check_mark:"
	case report.Failed:
		return ":x:"
	default:
		return ":white_medium_square:"
	}
}

func (r Report) checkLines() []string {
	lines := make([]string, 0, len(r.Checks))
	for _, c := range r.Checks {
		lines = append(lines, c.checkLine())
	}
	return lines
}

func (r Report) checksSection() string {
	if len(r.Checks) == 0 {
		return ""
	}
	return "Nightly checks\n" + strings.Join(r.checkLines(), "\n")
}

// checkTitleSuffix names the checks that did not pass, or "" when all passed.
func (r Report) checkTitleSuffix() string {
	var bad []string
	for _, c := range r.Checks {
		if c.Result == report.Failed || c.Result == report.NotRun {
			bad = append(bad, c.Name+" "+c.Result)
		}
	}
	if len(bad) == 0 {
		return ""
	}
	return " · checks: " + strings.Join(bad, ", ")
}

func (r Report) checksMarkdown() string {
	if len(r.Checks) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Nightly checks\n")
	for _, c := range r.Checks {
		b.WriteString("- " + c.checkLine() + "\n")
	}
	return b.String()
}
