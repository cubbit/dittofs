package kit

import (
	"runtime"
	"strings"

	"github.com/cubbit/dittofs/pkg/sim"
)

// maxSiteFrames bounds the frames one site walk reads: the frames from the
// seam to the journal's edge on any call the seam serves, with the test's own
// frames above them.
const maxSiteFrames = 128

const (
	// pkgJournal is the import path prefix of the journal tree, whose frames
	// a rule's Caller may name.
	pkgJournal = "github.com/cubbit/dittofs/pkg/journal"

	// pkgSim is the import path prefix of the fault rules the seam consults:
	// their frames are drawn below the seam's own ones, and no rule names them.
	pkgSim = "github.com/cubbit/dittofs/pkg/sim"

	// pkgKit is this package's import path: the seam's own frames, through
	// which every call reaches it.
	pkgKit = pkgJournal + "/journaltest/kit"
)

// under reports whether name is a function of the package at pkgPath or of
// one of its subpackages: a package's own functions sit behind its import
// path with a dot, a subpackage's with a slash, and a sibling whose path
// merely starts the same is neither.
func under(name, pkgPath string) bool {
	return strings.HasPrefix(name, pkgPath+".") || strings.HasPrefix(name, pkgPath+"/")
}

// aboveSeam returns the call sites a fault's rules may name: the function
// names of the frames between the seam and the journal's edge, drawn lazily
// so a rule that names no caller walks no stack.
//
// decision: the walk ends at the first frame outside pkg/journal, because
// the caller of a seam call is journal-side by contract. A journal path that
// runs through a non-journal frame — a stdlib wrapper — would not be named
// past it. Overturned by a row whose caller sits across such a frame.
func aboveSeam() sim.Site {
	return func() []string {
		var pcs [maxSiteFrames]uintptr
		// skip 1 leaves out runtime.Callers itself, whose frame is neither
		// the seam's nor journal-side; the closure's own kit frame follows it
		// and falls to the skip below.
		n := runtime.Callers(1, pcs[:])
		frames := runtime.CallersFrames(pcs[:n])

		var names []string
		for {
			f, more := frames.Next()
			switch name := f.Function; {
			case name == "":
				// a frame that names no function
			case under(name, pkgSim), under(name, pkgKit):
				// the fault machinery's and the seam's own frames
			case under(name, pkgJournal):
				// a journal-side frame, most recent first
				names = append(names, name)
			default:
				// the first frame off the journal ends the walk, so no rule
				// names the code above the journal.
				return names
			}
			if !more {
				return names
			}
		}
	}
}
