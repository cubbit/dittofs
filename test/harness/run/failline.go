package run

import (
	"bytes"
	"regexp"
)

// failLine is the line the scenarios' setup.sh prints for a scenario that
// failed, as its lib/report.sh writes it: "FAIL <scenario> (<date> <time>),
// <where> (logs: <directory>/)". where is "line N: <command>", the scenario's
// line and the command it ran there, or setup's last command when the run
// stopped in setup. The time and the directory change from run to run; where
// doesn't.
var failLine = regexp.MustCompile(`^FAIL (\S+) \(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\), (.+) \(logs: .*/\)$`)

// failLineMax bounds the line a stopWriter holds until its end. A FAIL line
// holds the scenario's name twice, the cache's directory and a command
// report.sh cuts at 200 characters, so a longer line isn't one.
const failLineMax = 4 << 10

// stopWriter keeps where setup.sh says a scenario stopped: the where of the
// last FAIL line naming it among the lines written to it.
type stopWriter struct {
	scenario string // the scenario's file name, as setup.sh is given it
	where    string
	line     []byte // the line written so far
	long     bool   // the line so far is longer than failLineMax
}

func (s *stopWriter) Write(p []byte) (int, error) {
	for rest := p; len(rest) > 0; {
		chunk, after, ended := bytes.Cut(rest, []byte("\n"))
		s.long = s.long || len(s.line)+len(chunk) > failLineMax
		if !s.long {
			s.line = append(s.line, chunk...)
		}
		if ended {
			if where, ok := stopOf(s.line, s.scenario); ok && !s.long {
				s.where = where
			}
			s.line, s.long = s.line[:0], false
		}
		rest = after
	}
	return len(p), nil
}

// stopOf is the where of line when it is setup.sh's FAIL line for scenario.
func stopOf(line []byte, scenario string) (string, bool) {
	m := failLine.FindSubmatch(line)
	if m == nil || string(m[1]) != scenario {
		return "", false
	}
	return string(m[2]), true
}
