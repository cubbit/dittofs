package vfs

import "time"

// pauseJoinsWith runs f between each join's overlay read and its record read
// from now on, until the test ends.
func (fs *Filesystem) pauseJoinsWith(t interface{ Cleanup(func()) }, f func()) {
	fs.betweenReads = f
	t.Cleanup(func() { fs.betweenReads = nil })
}

// awaitReleases waits until no release releaseOrphan started after its
// change's reply is still running, with a generous real-time backstop. It
// takes every token, so each running release's return of its own happens
// before it returns, then gives them back.
func (fs *Filesystem) awaitReleases(t interface {
	Helper()
	Fatalf(string, ...any)
}) {
	t.Helper()
	deadline := time.After(releasesBackstop)
	for i := range cap(fs.releases) {
		select {
		case fs.releases <- struct{}{}:
		case <-deadline:
			t.Fatalf("%d releases still running after their changes' replies %v on, want none", cap(fs.releases)-i, releasesBackstop)
		}
	}
	for range cap(fs.releases) {
		<-fs.releases
	}
}

// releasesBackstop bounds awaitReleases's wait.
const releasesBackstop = 30 * time.Second
