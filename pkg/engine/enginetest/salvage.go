package enginetest

import "github.com/cubbit/dittofs/pkg/journal"

// SalvageTo sets the engine's salvage.path to dir, live, so the next export
// of a stranded tag writes there, and a retried one too. It refuses by name
// until the engine exports stranded tags.
func (f *Fixture) SalvageTo(dir string) {
	f.t.Helper()
	f.t.Fatal(refuse("the salvage export"))
}

// LeaveTag writes n bytes on the real journal under tag, which no share
// record names, so the next restart finds the tag stranded. It refuses by
// name until the engine exports stranded tags.
func (f *Fixture) LeaveTag(tag journal.ShareTag, n int64) {
	f.t.Helper()
	f.t.Fatal(refuse("the stranded-tag writer"))
}
