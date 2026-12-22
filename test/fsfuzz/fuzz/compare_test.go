//go:build linux

package fuzz

import (
	"bytes"
	"encoding/binary"
	"math"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Creating a link or a node changes its parent's attributes and makes the
// next look at both names strict, though no data was written.
func TestMarkWritesLinkAndNode(t *testing.T) {
	for _, s := range []Step{
		{Op: "symlink", Args: map[string]string{"path": "d0/f1", "target": "f0"}},
		{Op: "mknod", Args: map[string]string{"path": "d0/p0", "type": "fifo"}},
	} {
		c := newComparer("smb", "sd", testResolver())
		c.markWrites(s, true)
		if !c.dirty[s.Args["path"]] || !c.dirty["d0"] {
			t.Errorf("%s: names not marked dirty: %v", s.Op, c.dirty)
		}
		if c.written[s.Args["path"]] {
			t.Errorf("%s: marked as a data write", s.Op)
		}
	}
}

// readlink changes nothing a later step sees, so a known divergence at it
// must not end the round.
func TestReadlinkIsUnchanging(t *testing.T) {
	if !unchanging["readlink"] {
		t.Fatal("readlink is not in unchanging")
	}
}

// A stat relates a link to its target's inode; an lstat does not; and when
// the target goes, the link's borrowed number goes with it.
func TestSymlinkInodeRelation(t *testing.T) {
	stat := func(op, p string, ino uint64) (Step, Reply) {
		return Step{Op: op, Args: map[string]string{"path": p}},
			Reply{Out: &Output{Stat: &StatOut{Type: "file", Ino: ino}}}
	}
	c := newComparer("smb", "sd", testResolver())
	c.symlink["f1"] = "f0"
	s, r := stat("stat", "f1", 10)
	d, _ := c.compare(s, r, Reply{Out: &Output{Stat: &StatOut{Type: "file", Ino: 100}}})
	if d != nil {
		t.Fatal(d)
	}
	if c.ino[0]["f0"] != 10 || c.ino[1]["f0"] != 100 {
		t.Fatalf("target not related: %v %v", c.ino[0], c.ino[1])
	}
	c.forget("f0")
	if _, ok := c.ino[0]["f1"]; ok {
		t.Fatal("link kept the gone target's number")
	}

	c = newComparer("smb", "sd", testResolver())
	c.symlink["f1"] = "f0"
	s, _ = stat("lstat", "f1", 11)
	lr := Reply{Out: &Output{Stat: &StatOut{Type: "symlink", Ino: 11}}}
	if d, _ := c.compare(s, lr, lr); d != nil {
		t.Fatalf("lstat: %+v", d)
	}
	if _, ok := c.ino[0]["f0"]; ok {
		t.Fatal("lstat related the target's inode")
	}
}

// On NFS the mount carries nosymfollow: a path through a link does not follow
// it, so the comparer must not relate the link's target inode or mark it
// written through the link. The successful stat reply is synthetic, to reach
// the relation code that would otherwise only see ELOOP.
func TestSymlinkNoFollowOnNFS(t *testing.T) {
	c := newComparer("nfs", "sd", testResolver())
	c.symlink["f1"] = "f0"
	stat := Step{Op: "stat", Args: map[string]string{"path": "f1"}}
	r := Reply{Out: &Output{Stat: &StatOut{Type: "file", Ino: 10}}}
	d := Reply{Out: &Output{Stat: &StatOut{Type: "file", Ino: 100}}}
	if div, _ := c.compare(stat, r, d); div != nil {
		t.Fatal(div)
	}
	if _, ok := c.ino[0]["f0"]; ok {
		t.Error("nosymfollow related the target inode")
	}
	c.markWrites(Step{Op: "pwrite", Args: map[string]string{"path": "f1"}}, true)
	if c.written["f0"] {
		t.Error("nosymfollow marked the link target written")
	}
	// A direct write to the target is not a write to the link either: an
	// lstat of the link reads the link's own times.
	c = newComparer("nfs", "sd", testResolver())
	c.symlink["f1"] = "f0"
	c.markWrites(Step{Op: "pwrite", Args: map[string]string{"path": "f0"}}, true)
	if !c.written["f0"] {
		t.Fatal("direct write to the target was not recorded")
	}
	if c.wasWritten("f1") || c.dirty["f1"] {
		t.Error("nosymfollow counted a write to the link target as a write to the link")
	}
}

// A link names a path: renaming the target does not re-point it, and a file
// renamed over the link stops being a link.
func TestSymlinkMapAcrossRename(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	c.symlink["f1"] = "f0"
	c.move("f0", "d0/f0")
	if got := c.symlink["f1"]; got != "f0" {
		t.Fatalf("target rename re-pointed the link to %q", got)
	}
	c.move("f2", "f1")
	if _, ok := c.symlink["f1"]; ok {
		t.Fatal("a file renamed over a link kept the link")
	}
}

// A case alias of a link names the same link; removing the target keeps the
// path the link names but drops the number it borrowed.
func TestSymlinkAliasesAndTargetRemoval(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	c.symlink["d0/f1"] = "d0/f0"
	if got, ok := c.linkTarget("D0/F1"); !ok || got != "d0/f0" {
		t.Fatalf("case alias not matched: %q %v", got, ok)
	}
	c.ino[0]["d0/F1"], c.ino[1]["d0/F1"] = 10, 100
	c.forget("d0/f0")
	if _, ok := c.linkTarget("d0/f1"); !ok {
		t.Fatal("removing the target dropped the link")
	}
	if _, ok := c.ino[0]["d0/F1"]; ok {
		t.Fatal("link kept the removed target's number")
	}
}

// A link renamed into another directory re-resolves its relative target,
// and a hard link of it in another directory names that directory's target.
func TestSymlinkRenamedAcrossDirectories(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	c.symlink["f1"], c.symlinkRaw["f1"] = "f0", "f0"
	c.move("f1", "d0/f1")
	if got := c.symlink["d0/f1"]; got != "d0/f0" {
		t.Fatalf("moved link names %q, want d0/f0", got)
	}
	c.addLink("d0/f1", "f2")
	if got, ok := c.linkTarget("f2"); !ok || got != "f0" {
		t.Fatalf("hard link in another directory names %q, want f0", got)
	}
}

// A link moved with its directory keeps resolving below the new name.
func TestSymlinkMovesWithItsDirectory(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	c.symlink["d0/f1"], c.symlinkRaw["d0/f1"] = "d0/f0", "f0"
	c.move("d0", "d1")
	if got := c.symlink["d1/f1"]; got != "d1/f0" {
		t.Fatalf("moved link names %q, want d1/f0", got)
	}
}

// stat and lstat of a link are different objects and keep separate times.
func TestSymlinkStatAndLstatKeepSeparateTimes(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	c.symlink["f1"] = "f0"
	reply := func(mtime int64) Reply {
		return Reply{Out: &Output{Stat: &StatOut{Type: "file", Mtime: mtime}}}
	}
	stat := Step{Op: "stat", Args: map[string]string{"path": "f1"}}
	lstat := Step{Op: "lstat", Args: map[string]string{"path": "f1"}}
	if d, _ := c.compare(stat, reply(0), reply(0)); d != nil {
		t.Fatal(d)
	}
	if d, _ := c.compare(lstat, reply(1e12), reply(1e12)); d != nil {
		t.Fatal(d)
	}
	// The target moves on both sides; if the link shared the stat key, only
	// one side would look advanced.
	if d, _ := c.compare(stat, reply(2e12), reply(1e12)); d != nil {
		t.Fatalf("lstat shared stat's time: %+v", d)
	}
}

// Unlinking a link drops its entry, so a later file at the same name does
// not mark the old target written.
func TestUnlinkedSymlinkDropsItsEntry(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	for _, s := range []Step{
		{Op: "symlink", Args: map[string]string{"path": "d0/f1", "target": "f0"}},
		{Op: "unlink", Args: map[string]string{"path": "d0/f1"}},
	} {
		if d, _ := c.compare(s, Reply{}, Reply{}); d != nil {
			t.Fatal(d)
		}
	}
	c.slotPath["alice.h0"] = "d0/f1"
	c.markWrites(Step{Op: "pwrite", Args: map[string]string{"slot": "alice.h0"}}, true)
	if c.wasWritten("d0/f0") {
		t.Fatal("a file at the unlinked link's name marked the old target written")
	}
	if c.dirty["d0/f0"] {
		t.Fatal("a file at the unlinked link's name marked the old target dirty")
	}
}

// A write through a symlink marks the target as written, and a direct write
// to the target marks the link, so a cached mtime is excused on either name.
func TestWriteThroughSymlinkMarksTarget(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	link := Step{Op: "symlink", Args: map[string]string{"path": "d0/f1", "target": "f0"}}
	if d, _ := c.compare(link, Reply{}, Reply{}); d != nil {
		t.Fatal(d)
	}
	c.slotPath["alice.h0"] = "d0/f1"
	c.markWrites(Step{Op: "pwrite", Args: map[string]string{"slot": "alice.h0"}}, true)
	if !c.wasWritten("d0/f0") || !c.dirty["d0/f0"] {
		t.Fatal("write through the link did not mark the target")
	}
	if !c.wasWritten("d0/f1") || !c.dirty["d0/f1"] {
		t.Fatal("write through the link did not mark the link")
	}
	c2 := newComparer("smb", "sd", testResolver())
	c2.symlink["d0/f1"] = "d0/f0"
	c2.markWrites(Step{Op: "truncate", Args: map[string]string{"path": "d0/f0"}}, true)
	if !c2.wasWritten("d0/f1") || !c2.dirty["d0/f1"] {
		t.Fatal("write to the target did not mark its link")
	}
	// A link created after the target was written still sees the write.
	c3 := newComparer("smb", "sd", testResolver())
	c3.markWrites(Step{Op: "truncate", Args: map[string]string{"path": "d0/f0"}}, true)
	c3.symlink["d0/f1"] = "d0/f0"
	if !c3.wasWritten("d0/f1") {
		t.Fatal("a later link did not see the target's write")
	}
	// A directory above the target is not the link.
	if got, ok := c3.linkTarget("d0"); ok {
		t.Fatalf("directory d0 matched link target %q", got)
	}
	if c3.wasWritten("d0") {
		t.Fatal("writing below d0 marked d0 as written")
	}
}

func TestCompareReadlink(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	s := Step{Op: "readlink", Args: map[string]string{"path": "f1"}}
	d, _ := c.compare(s, Reply{Out: &Output{Bytes: []byte("f0")}}, Reply{Out: &Output{Bytes: []byte("f2")}})
	if d == nil || d.Sig != "readlink:target" || d.Ref != `"f0"` || d.Dut != `"f2"` {
		t.Fatalf("got %+v", d)
	}
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: []byte("f0")}}, Reply{Out: &Output{Bytes: []byte("f0")}}); d != nil {
		t.Fatalf("equal targets: got %+v", d)
	}
}

func TestGetbtimeAllOnesIsNotZero(t *testing.T) {
	all := bytes.Repeat([]byte{0xFF}, 8)
	zero := make([]byte, 8)
	tick := func(v uint64) []byte {
		b := make([]byte, 8)
		binary.LittleEndian.PutUint64(b, v)
		return b
	}
	s := Step{Op: "getbtime", Args: map[string]string{"path": "f0"}}

	for _, tc := range []struct {
		name     string
		ref, dut []byte
		sig      string
	}{
		{"valid ref, invalid dut", zero, all, "getbtime:ftbtime:invalid:dut"},
		{"invalid ref, valid dut", all, zero, "getbtime:ftbtime:invalid:ref"},
		{"two different invalid values", all, tick(math.MaxInt64 + 1), "getbtime:ftbtime:invalid:both"},
	} {
		c := newComparer("smb", "sd", testResolver())
		if d, _ := c.compare(s, Reply{Out: &Output{Bytes: tc.ref}}, Reply{Out: &Output{Bytes: tc.dut}}); d == nil || d.Sig != tc.sig {
			t.Errorf("%s: got %+v, want %s", tc.name, d, tc.sig)
		}
	}

	c := newComparer("smb", "sd", testResolver())
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: all}}, Reply{Out: &Output{Bytes: all}}); d != nil {
		t.Fatalf("all-ones vs all-ones: got %+v, want agreement", d)
	}

	c = newComparer("smb", "sd", testResolver())
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: tick(0)}}, Reply{Out: &Output{Bytes: tick(5_000_000)}}); d != nil {
		t.Fatalf("valid values within the first-look slack: got %+v, want agreement", d)
	}

	c = newComparer("smb", "sd", testResolver())
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: tick(math.MaxInt64)}}, Reply{Out: &Output{Bytes: tick(math.MaxInt64)}}); d != nil {
		t.Fatalf("largest valid FILETIME: got %+v, want agreement", d)
	}
}

// On NFS a directory's size is the server's allocation: ext4 via knfsd reports
// its directory block, DittoFS reports 0. It is a note, not a divergence, and
// the comparer keeps checking the remaining directory attributes.
func TestDirectorySizeNoteOnNFS(t *testing.T) {
	stat := func(size int64, typ string) Reply {
		return Reply{Out: &Output{Stat: &StatOut{
			Type: typ, Size: size, Nlink: 2, Perm: 0o755, UID: 1000, GID: 1000,
		}}}
	}
	for _, op := range []string{"stat", "lstat", "fstat"} {
		c := newComparer("nfs", "sd", testResolver())
		s := Step{Op: op, Args: map[string]string{"path": "d0"}}
		d, notes := c.compare(s, stat(4096, "dir"), stat(0, "dir"))
		if d != nil {
			t.Errorf("%s: directory size diverged: %+v", op, d)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], "size: ref 4096, dut 0 (directory") {
			t.Errorf("%s: notes = %q, want one directory-size note", op, notes)
		}
	}

	c := newComparer("nfs", "sd", testResolver())
	r, dut := stat(4096, "dir"), stat(0, "dir")
	dut.Out.Stat.Nlink = 3
	s := Step{Op: "stat", Args: map[string]string{"path": "d0"}}
	if d, _ := c.compare(s, r, dut); d == nil || d.Sig != "stat:nlink:dir" {
		t.Errorf("directory nlink after size note: got %+v, want stat:nlink:dir", d)
	}

	for _, tc := range []struct {
		name, proto, op, typ string
		refSize, dutSize     int64
		want                 string
	}{
		{"file size NFS", "nfs", "stat", "file", 4096, 0, "stat:size:file"},
		{"symlink size NFS", "nfs", "lstat", "symlink", 2, 0, "lstat:size:symlink"},
		{"directory size SMB", "smb", "stat", "dir", 4096, 0, "stat:size:dir"},
	} {
		c := newComparer(tc.proto, "sd", testResolver())
		s := Step{Op: tc.op, Args: map[string]string{"path": "p"}}
		if d, _ := c.compare(s, stat(tc.refSize, tc.typ), stat(tc.dutSize, tc.typ)); d == nil || d.Sig != tc.want {
			t.Errorf("%s: got %+v, want %s", tc.name, d, tc.want)
		}
	}
}

// On NFSv4.2 the comparer narrows a v4.2-only divergence to its class: an
// ALLOCATE DittoFS refuses and a CLONE the reference cannot do; a COPY count
// difference stays an ordinary divergence.
func TestComparerV42Classes(t *testing.T) {
	c := newComparer("nfs", "sd", testResolver(), map[string]string{"vers": "4.2"})
	fallocate := Step{Op: "fallocate", Args: map[string]string{"mode": "0", "off": "0", "len": "1"}}
	dv, _ := c.compare(fallocate, Reply{Errno: 0}, Reply{Errno: int(unix.EOPNOTSUPP)})
	if dv == nil || dv.Sig != "fallocate:errno:allocate" {
		t.Fatalf("allocate: %+v, want fallocate:errno:allocate", dv)
	}
	fallocate.Args["mode"] = "UNKNOWN_MODE"
	dv, _ = c.compare(fallocate, Reply{Errno: 0}, Reply{Errno: int(unix.EOPNOTSUPP)})
	if dv == nil || dv.Sig == "fallocate:errno:allocate" {
		t.Fatalf("unknown mode: %+v, want a plain errno divergence", dv)
	}
	for _, mode := range []string{"PUNCH_HOLE|KEEP_SIZE", "KEEP_SIZE", "ZERO_RANGE|KEEP_SIZE"} {
		fallocate.Args["mode"] = mode
		dv, _ = c.compare(fallocate, Reply{Errno: 0}, Reply{Errno: int(unix.EOPNOTSUPP)})
		if dv == nil || dv.Sig == "fallocate:errno:allocate" {
			t.Fatalf("%s: %+v, want a plain errno divergence", mode, dv)
		}
	}
	fallocate.Args["mode"] = "ZERO_RANGE"
	dv, _ = c.compare(fallocate, Reply{Errno: 0}, Reply{Errno: int(unix.EOPNOTSUPP)})
	if dv == nil || dv.Sig != "fallocate:errno:allocate" {
		t.Fatalf("zero range: %+v, want fallocate:errno:allocate", dv)
	}
	// Negative rows: other errnos stay ordinary divergences.
	fallocate.Args["mode"] = "0"
	for _, tc := range []struct{ ref, dut int }{{0, int(unix.EIO)}, {int(unix.EOPNOTSUPP), 0}} {
		dv, _ = c.compare(fallocate, Reply{Errno: tc.ref}, Reply{Errno: tc.dut})
		if dv == nil || dv.Sig == "fallocate:errno:allocate" {
			t.Fatalf("fallocate %v/%v: %+v, want a plain divergence", tc.ref, tc.dut, dv)
		}
	}
	old := newComparer("nfs", "sd", testResolver(), map[string]string{"vers": "4.1"})
	dv, _ = old.compare(fallocate, Reply{Errno: 0}, Reply{Errno: int(unix.EOPNOTSUPP)})
	if dv == nil || dv.Sig == "fallocate:errno:allocate" {
		t.Fatalf("vers 4.1 fallocate: %+v, want a plain divergence", dv)
	}
	clone := Step{Op: "ficlone_range", Args: map[string]string{"slot": "h0", "slot2": "h1", "off": "0", "off2": "0", "len": "1"}}
	for _, tc := range []struct {
		ref, dut int
		want     string
	}{
		{int(unix.EOPNOTSUPP), 0, "ficlone_range:errno:noreflink"},
		{int(unix.EOPNOTSUPP), int(unix.EINVAL), "ficlone_range:errno:noreflink"},
		{int(unix.EINVAL), 0, "ficlone_range:errno:noreflink"},
		{int(unix.EIO), 0, "ficlone_range:errno:EIO/OK"},
		{int(unix.EOPNOTSUPP), int(unix.EIO), "ficlone_range:errno:ENOTSUP/EIO"},
		{int(unix.EINVAL), int(unix.EINVAL), ""},
		{0, int(unix.EOPNOTSUPP), "ficlone_range:errno:OK/ENOTSUP"},
	} {
		dv, _ = c.compare(clone, Reply{Errno: tc.ref}, Reply{Errno: tc.dut})
		if tc.want == "" {
			if dv != nil {
				t.Fatalf("clone %v/%v: unexpected %+v", tc.ref, tc.dut, dv)
			}
			continue
		}
		if dv == nil || dv.Sig != tc.want {
			t.Fatalf("clone %v/%v: %+v, want %s", tc.ref, tc.dut, dv, tc.want)
		}
	}
	xattr := Step{Op: "setxattr", Args: map[string]string{"path": "f0", "name": "user.a", "value": "seq:4096", "flags": "0"}}
	dv, _ = c.compare(xattr, Reply{Errno: int(unix.ENOSPC)}, Reply{Errno: 0})
	if dv == nil || dv.Sig != "setxattr:errno:enospc" {
		t.Fatalf("large xattr: %+v, want setxattr:errno:enospc", dv)
	}
	dv, _ = old.compare(xattr, Reply{Errno: int(unix.ENOSPC)}, Reply{Errno: 0})
	if dv == nil || dv.Sig == "setxattr:errno:enospc" {
		t.Fatalf("vers 4.1 xattr: %+v, want a plain divergence", dv)
	}
	xattr.Args["value"] = "seq:1"
	dv, _ = c.compare(xattr, Reply{Errno: int(unix.ENOSPC)}, Reply{Errno: 0})
	if dv == nil || dv.Sig == "setxattr:errno:enospc" {
		t.Fatalf("small xattr: %+v, want a plain divergence", dv)
	}
	dv, _ = c.compare(xattr, Reply{Errno: 0}, Reply{Errno: int(unix.ENOSPC)})
	if dv == nil || dv.Sig == "setxattr:errno:enospc" {
		t.Fatalf("reverse xattr: %+v, want a plain divergence", dv)
	}
	xattr.Args["value"] = "seq:4096"
	dv, _ = c.compare(xattr, Reply{Errno: int(unix.ENOSPC)}, Reply{Errno: int(unix.EIO)})
	if dv == nil || dv.Sig == "setxattr:errno:enospc" {
		t.Fatalf("mixed xattr: %+v, want a plain divergence", dv)
	}
	unalignedOff := Step{Op: "ficlone_range", Args: map[string]string{"slot": "h0", "slot2": "h1", "off": "1", "off2": "0", "len": "4096"}}
	dv, _ = c.compare(unalignedOff, Reply{Errno: int(unix.EINVAL)}, Reply{Errno: 0})
	if dv == nil || dv.Sig != "ficlone_range:errno:noreflink" {
		t.Fatalf("unaligned off clone: %+v, want ficlone_range:errno:noreflink", dv)
	}
	aligned := Step{Op: "ficlone_range", Args: map[string]string{"slot": "h0", "slot2": "h1", "off": "0", "off2": "0", "len": "4096"}}
	dv, _ = c.compare(aligned, Reply{Errno: int(unix.EINVAL)}, Reply{Errno: 0})
	if dv == nil || dv.Sig == "ficlone_range:errno:noreflink" {
		t.Fatalf("aligned EINVAL/OK clone: %+v, want a plain divergence", dv)
	}
	oldClone := Step{Op: "ficlone_range", Args: map[string]string{"slot": "h0", "slot2": "h1", "off": "0", "off2": "0", "len": "1"}}
	dv, _ = old.compare(oldClone, Reply{Errno: int(unix.EOPNOTSUPP)}, Reply{Errno: 0})
	if dv == nil || dv.Sig == "ficlone_range:errno:noreflink" {
		t.Fatalf("vers 4.1 clone: %+v, want a plain divergence", dv)
	}
	copyStep := Step{Op: "copy_file_range", Args: map[string]string{"slot": "h0", "slot2": "h1", "off": "0", "off2": "0", "len": "100"}}
	dv, _ = c.compare(copyStep, Reply{Out: &Output{N: 40}}, Reply{Out: &Output{N: 100}})
	if dv == nil || dv.Sig != "copy_file_range:count" {
		t.Fatalf("short copy: %+v, want a count divergence", dv)
	}
}
