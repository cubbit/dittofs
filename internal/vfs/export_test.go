package vfs

import "time"

// pauseJoinsWith runs f between each join's overlay read and its record read
// from now on, until the test ends.
func (fs *Filesystem) pauseJoinsWith(t interface{ Cleanup(func()) }, f func()) {
	fs.betweenReads = f
	t.Cleanup(func() { fs.betweenReads = nil })
}

// awaitReleases waits until no release releaseOrphan started after its
// change's reply is still running, with a generous real-time backstop.
func (fs *Filesystem) awaitReleases(t interface {
	Helper()
	Fatalf(string, ...any)
}) {
	t.Helper()
	deadline := time.Now().Add(releasesBackstop)
	for len(fs.releases) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d releases still running after their changes' replies %v on, want none", len(fs.releases), releasesBackstop)
		}
		time.Sleep(time.Millisecond) // a pause between polls of the real condition
	}
}

// releasesBackstop bounds awaitReleases's wait.
const releasesBackstop = 30 * time.Second
