package kit

import (
	"errors"
	"io/fs"
	"strings"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"github.com/cubbit/dittofs/pkg/sim"
)

// Faults is a programmable fault layer wrapped over a storage.FS. A rule
// fails storage calls of one operation on files whose name matches a pattern,
// optionally only calls that touch a byte range, from a chosen matching call
// for a chosen count.
type Faults struct {
	mu    sync.Mutex
	next  int
	rules []faultRule
}

type faultRule struct {
	id     int
	op     string
	name   string
	ranged bool
	off    int64
	end    int64
	from   int
	count  int
	err    error
	seen   int
}

// NewFaults returns an empty fault layer.
func NewFaults() *Faults { return &Faults{} }

// Fail adds a rule that fails every call of op on files matching name.
func (f *Faults) Fail(op, name string, err error) int {
	return f.add(faultRule{op: op, name: name, err: err})
}

// FailFrom adds a rule that fails matching calls numbered from through
// from+count-1, or every matching call from from on when count is zero.
func (f *Faults) FailFrom(op, name string, from, count int, err error) int {
	return f.add(faultRule{op: op, name: name, from: from, count: count, err: err})
}

// FailRange adds a rule that fails every call of op on files matching name
// whose byte range overlaps [off, end).
func (f *Faults) FailRange(op, name string, off, end int64, err error) int {
	return f.add(faultRule{op: op, name: name, ranged: true, off: off, end: end, err: err})
}

// FailRangeFrom is FailRange for matching calls numbered from through
// from+count-1, or every matching call from from on when count is zero.
func (f *Faults) FailRangeFrom(op, name string, off, end int64, from, count int, err error) int {
	return f.add(faultRule{op: op, name: name, ranged: true, off: off, end: end, from: from, count: count, err: err})
}

// Remove drops the rule id returns.
func (f *Faults) Remove(id int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.rules {
		if f.rules[i].id == id {
			f.rules = append(f.rules[:i], f.rules[i+1:]...)
			return
		}
	}
}

// Clear drops every rule.
func (f *Faults) Clear() {
	f.mu.Lock()
	f.rules = nil
	f.mu.Unlock()
}

func (f *Faults) add(r faultRule) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	r.id = f.next
	f.rules = append(f.rules, r)
	return r.id
}

// Wrap returns a storage.FS whose calls consult f before reaching base.
func (f *Faults) Wrap(base storage.FS) storage.FS {
	return faultFS{base: base, faults: f}
}

// fail consults the rules for one call. When ranged is set, off and end are
// the call's half-open byte range.
func (f *Faults) fail(op, name string, ranged bool, off, end int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.rules {
		r := &f.rules[i]
		if r.op != op && r.op != "*" {
			continue
		}
		if !faultNameMatch(r.name, name) {
			continue
		}
		if r.ranged {
			if !ranged || off >= r.end || r.off >= end {
				continue
			}
		}
		r.seen++
		from := max(r.from, 1)
		if r.seen < from || (r.count > 0 && r.seen >= from+r.count) {
			continue
		}
		return r.err
	}
	return nil
}

func faultNameMatch(pattern, name string) bool {
	if sim.Match(pattern, name) {
		return true
	}
	if i := strings.IndexByte(name, '.'); i > 0 {
		return sim.Match(pattern, name[:i]+".seg")
	}
	return false
}

type faultFS struct {
	base   storage.FS
	faults *Faults
}

var (
	_ storage.FS          = faultFS{}
	_ storage.DeviceSizer = faultFS{}
)

func (f faultFS) Create(name string) (storage.File, error) {
	if err := f.faults.fail(OpCreate, name, false, 0, 0); err != nil {
		return nil, err
	}
	file, err := f.base.Create(name)
	if err != nil {
		return nil, err
	}
	return faultFile{base: file, faults: f.faults}, nil
}

func (f faultFS) Open(name string) (storage.File, error) {
	if err := f.faults.fail(OpOpen, name, false, 0, 0); err != nil {
		return nil, err
	}
	file, err := f.base.Open(name)
	if err != nil {
		return nil, err
	}
	return faultFile{base: file, faults: f.faults}, nil
}

func (f faultFS) Rename(oldName, newName string) error {
	if err := f.faults.fail(OpRename, oldName, false, 0, 0); err != nil {
		return err
	}
	return f.base.Rename(oldName, newName)
}

func (f faultFS) Remove(name string) error {
	if err := f.faults.fail(OpRemove, name, false, 0, 0); err != nil {
		return err
	}
	return f.base.Remove(name)
}

func (f faultFS) List() ([]string, error) {
	if err := f.faults.fail(OpList, "", false, 0, 0); err != nil {
		return nil, err
	}
	return f.base.List()
}

func (f faultFS) SyncDir() error {
	if err := f.faults.fail(OpSyncDir, "", false, 0, 0); err != nil {
		return err
	}
	return f.base.SyncDir()
}

func (f faultFS) DeviceSize() (int64, error) {
	sizer, ok := f.base.(storage.DeviceSizer)
	if !ok {
		return 0, &fs.PathError{Op: "device_size", Err: errors.New("kit: storage has no device size")}
	}
	return sizer.DeviceSize()
}

type faultFile struct {
	base   storage.File
	faults *Faults
}

var (
	_ storage.File         = faultFile{}
	_ storage.VectorWriter = faultFile{}
)

func (f faultFile) Name() string { return f.base.Name() }

func (f faultFile) ReadAt(p []byte, off int64) (int, error) {
	if err := f.faults.fail(OpRead, f.base.Name(), true, off, off+int64(len(p))); err != nil {
		return 0, err
	}
	return f.base.ReadAt(p, off)
}

func (f faultFile) ReadAtDirect(p []byte, off int64) (int, error) {
	if err := f.faults.fail(OpReadDirect, f.base.Name(), true, off, off+int64(len(p))); err != nil {
		return 0, err
	}
	return f.base.ReadAtDirect(p, off)
}

func (f faultFile) WriteAt(p []byte, off int64) (int, error) {
	if err := f.faults.fail(OpWrite, f.base.Name(), true, off, off+int64(len(p))); err != nil {
		return 0, err
	}
	return f.base.WriteAt(p, off)
}

func (f faultFile) WritevAt(bufs [][]byte, off int64) (int, error) {
	var n int64
	for _, b := range bufs {
		n += int64(len(b))
	}
	if err := f.faults.fail(OpWrite, f.base.Name(), true, off, off+n); err != nil {
		return 0, err
	}
	if vw, ok := f.base.(storage.VectorWriter); ok {
		return vw.WritevAt(bufs, off)
	}
	joined := make([]byte, 0, n)
	for _, b := range bufs {
		joined = append(joined, b...)
	}
	return f.base.WriteAt(joined, off)
}

func (f faultFile) Allocate(off, n int64) error {
	if err := f.faults.fail(OpAllocate, f.base.Name(), true, off, off+n); err != nil {
		return err
	}
	return f.base.Allocate(off, n)
}

func (f faultFile) Sync() error {
	if err := f.faults.fail(OpSync, f.base.Name(), false, 0, 0); err != nil {
		return err
	}
	return f.base.Sync()
}

func (f faultFile) Truncate(size int64) error {
	if err := f.faults.fail(OpTruncate, f.base.Name(), false, 0, 0); err != nil {
		return err
	}
	return f.base.Truncate(size)
}

func (f faultFile) Size() (int64, error) { return f.base.Size() }
func (f faultFile) Close() error         { return f.base.Close() }
