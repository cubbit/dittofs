package run

import (
	"bytes"
	"regexp"
)

// fuzzFlag finds go test's -fuzz flag in a command's text, a script's
// included, quoted or not, and not -fuzztime or -fuzzminimizetime, which
// name no target.
var fuzzFlag = regexp.MustCompile(`(?:^|[\s"'])--?(?:test\.)?fuzz[=\s]`)

// fuzzes reports whether a command's text passes go test a -fuzz pattern.
func fuzzes(text string) bool { return fuzzFlag.MatchString(text) }

// fuzzProgress is the line go test's fuzzing coordinator prints from the
// moment it starts, while it gathers its baseline coverage, and every few
// seconds after. go test exits 0 without it whenever a -fuzz fuzzed nothing:
// no fuzz test of the package matches the pattern, the package has no fuzz
// test or no test files left, or the target skipped before it fuzzed. It is
// matched anywhere in a line, so -json's quoted output holds it too.
var fuzzProgress = []byte("fuzz: elapsed: ")

// fuzzWatch reports whether what was written to it holds fuzzProgress. It
// keeps only the last bytes of what it was given, so a long fuzz run's output
// costs it nothing.
type fuzzWatch struct {
	fuzzed bool
	tail   []byte // the end of what was written, too short to hold the mark
}

func (f *fuzzWatch) Write(p []byte) (int, error) {
	if f.fuzzed {
		return len(p), nil
	}
	f.tail = append(f.tail, p...)
	if bytes.Contains(f.tail, fuzzProgress) {
		f.fuzzed, f.tail = true, nil
		return len(p), nil
	}
	if keep := len(fuzzProgress) - 1; len(f.tail) > keep {
		f.tail = append(f.tail[:0], f.tail[len(f.tail)-keep:]...)
	}
	return len(p), nil
}
