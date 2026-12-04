package vfs

// pauseJoinsWith runs f between each join's overlay read and its record read
// from now on, until the test ends.
func (fs *Filesystem) pauseJoinsWith(t interface{ Cleanup(func()) }, f func()) {
	fs.betweenReads = f
	t.Cleanup(func() { fs.betweenReads = nil })
}
