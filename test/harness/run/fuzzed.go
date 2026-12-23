package run

import (
	"bytes"
	"regexp"
)

// fuzzFlag finds go test's -fuzz flag in a command's text, a script's
// included, and not -fuzztime or -fuzzminimizetime, which name no target.
var fuzzFlag = regexp.MustCompile(`(?:^|\s)--?(?:test\.)?fuzz[=\s]`)

// fuzzes reports whether a command's text passes go test a -fuzz pattern.
func fuzzes(text string) bool { return fuzzFlag.MatchString(text) }

// idleMarks are what go test prints, exiting 0, when a -fuzz fuzzed
// nothing: the test binary's warning when no fuzz test of the package
// matches the pattern, as when its target was renamed or deleted, and go
// test's own line for a package that has no test files left to build one
// from. Each is matched anywhere in a line, so -json's quoted output holds
// it too.
var idleMarks = []struct{ text, why string }{
	{"testing: warning: no fuzz tests to fuzz", "no fuzz test matches its -fuzz pattern"},
	{"[no test files]", "its package has no test files"},
}

// idleMarkMax is the longest of idleMarks, so a mark split across two writes
// is found within the bytes a write keeps from the one before it.
var idleMarkMax = func() (n int) {
	for _, m := range idleMarks {
		n = max(n, len(m.text))
	}
	return n
}()

// idleFuzz keeps why a fuzzing command fuzzed nothing: the first of
// idleMarks in what was written to it. It holds only the last bytes of
// what it was given, so a long fuzz run's output costs it nothing.
type idleFuzz struct {
	why  string
	tail []byte // the end of what was written, too short to hold a whole mark
}

func (f *idleFuzz) Write(p []byte) (int, error) {
	if f.why != "" {
		return len(p), nil
	}
	f.tail = append(f.tail, p...)
	for _, m := range idleMarks {
		if bytes.Contains(f.tail, []byte(m.text)) {
			f.why, f.tail = m.why, nil
			return len(p), nil
		}
	}
	if keep := idleMarkMax - 1; len(f.tail) > keep {
		f.tail = append(f.tail[:0], f.tail[len(f.tail)-keep:]...)
	}
	return len(p), nil
}
