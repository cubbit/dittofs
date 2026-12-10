package badgerkv

import (
	"os"

	"golang.org/x/sys/unix"
)

// fileStamp reads f's stamp, and whether f has been unlinked since it was
// opened. Linux sets a file's mtime on the first write through a shared
// mapping to a page that a sync has cleaned, so a write to a file Badger
// writes through its mapping shows here once a sync has covered the one
// before it.
func fileStamp(f *os.File) (s stamp, gone bool, err error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return stamp{}, false, err
	}
	return stamp{mtime: st.Mtim.Nano(), size: st.Size}, st.Nlink == 0, nil
}

// nowStamp reads the filesystem's own time, the stamp a write to a file in
// dir made now would get: it sets dir's mtime to now and reads it back. A
// stamp taken from the process's clock could be finer than the
// filesystem's, or ahead of its coarse clock, and so compare unequal to a
// write's stamp that the filesystem had rounded to an equal one.
func nowStamp(dir string) (int64, error) {
	ts := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, {Nsec: unix.UTIME_NOW}}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, dir, ts, 0); err != nil {
		return 0, err
	}
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return 0, err
	}
	return st.Mtim.Nano(), nil
}

// skipsUnchanged reports whether a sync may skip a file whose stamp has not
// changed: not on tmpfs or ramfs, which keep no page a sync cleans, so a
// write through a mapping sets no mtime there after the first, and a sync
// costs nothing to skip.
func skipsUnchanged(dir string) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false, err
	}
	return st.Type != unix.TMPFS_MAGIC && st.Type != unix.RAMFS_MAGIC, nil
}
