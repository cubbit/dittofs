package badgerkv

import (
	"os"
	"time"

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
// changed: only on a filesystem whose write fault on a mapped page stamps the
// mtime that fstat then reads, and whose stamps are finer than a second.
// FUSE caches the mtime and does not stamp a mapped write, tmpfs and ramfs
// keep no page a sync cleans, and on those, as on any filesystem not listed,
// every sync syncs every file.
//
// decision: a stamp of whole seconds, which some filesystems give for a
// small inode, is taken as a coarse filesystem, where a clock stepped back
// a second would stamp a missed write with the stamp a sync read (see
// syncedFile). A probe falling exactly on a second leaves the skip off for
// that store's life, which costs syncs, never durability.
func skipsUnchanged(dir string) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false, err
	}
	switch int64(st.Type) {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.F2FS_SUPER_MAGIC, unix.BCACHEFS_SUPER_MAGIC:
	default:
		return false, nil
	}
	now, err := nowStamp(dir)
	if err != nil {
		return false, err
	}
	return now%int64(time.Second) != 0, nil
}
