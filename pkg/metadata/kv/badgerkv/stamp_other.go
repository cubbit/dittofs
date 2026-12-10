//go:build !linux

package badgerkv

import "os"

// fileStamp reads nothing: no file is skipped off Linux.
func fileStamp(*os.File) (stamp, bool, error) { return stamp{}, false, nil }

func nowStamp(string) (int64, error) { return 0, nil }

// skipsUnchanged is false off Linux, where a write through a mapping is not
// known to set the file's mtime before the next sync, so every sync syncs
// every file.
func skipsUnchanged(string) (bool, error) { return false, nil }
