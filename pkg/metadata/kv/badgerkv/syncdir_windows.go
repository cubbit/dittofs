package badgerkv

// keepOpen is false on Windows, where an open file cannot be deleted, so a
// file kept open would fail Badger's delete of a retired memtable WAL.
const keepOpen = false

// syncDir does nothing on Windows.
//
// decision: Windows cannot flush a directory handle, and NTFS journals the
// entry of a file created in a directory, so the entry of a new memtable or
// value-log file is durable without one. A crash test on Windows that loses
// a new file's entry after its first acknowledged commit would overturn this.
func syncDir(string) error { return nil }
