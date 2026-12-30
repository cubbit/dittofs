package node_test

import (
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// What an SMB client marks a file or a directory with, and NFS then meets.

const (
	op4Remove = 28 // RFC 8881 section 18.25

	smbWriteAttributes = 0x00000180 // FILE_READ_ATTRIBUTES and FILE_WRITE_ATTRIBUTES
	smbMarkReadOnly    = 0x1        // a FileAttributes of FileBasicInformation (MS-FSCC 2.6)
	smbMarkNormal      = 0x80       // no other one, where 0 changes none
)

// marked gives the file at path in o's share the attributes, over SMB, on an open for them alone.
func (o *smbOpen) marked(t *testing.T, path string, attributes uint32) {
	t.Helper()
	const size, attributesAt = 40, 32
	info := make([]byte, size)
	binary.LittleEndian.PutUint32(info[attributesAt:], attributes)
	f := o.opens(t, smbCreateBody(path, smbWriteAttributes, smbExisting, 0))
	f.gets(t, smbSetInfo, smbSetInfoBody(f.id, smbBasicInfo, info))
	f.ends(t)
}

// removes4 is the status of an NFSv4 REMOVE of name in dir.
func (n *crossNode) removes4(t *testing.T, dir vfs.Handle, name string) uint32 {
	t.Helper()
	var w nfswire.Writer
	w.Uint32(op4Remove)
	w.Opaque([]byte(name))
	st, _ := n.nfs4.do(t, "REMOVE", putFH(dir), w.Bytes())
	return st
}

// RFC 20 section 7.4's rename "over NFS of a directory marked delete on close over SMB": once
// the open that marked it is closed, while another holds it, NFS may neither rename it nor make
// a file in it. It goes with that other open. Catches a mark only SMB's opens look at, with
// which a directory is gone under the name NFS has just given it.
func TestADirectoryMarkedForDeletionKeepsItsNameOverNFS(t *testing.T) {
	n := newCrossNode(t)
	n.nfs3.makes(t, nfs3Mkdir, n.root, "marked", set3{mode: 0o777})
	dir := n.nfs3.makes(t, nfs3Mkdir, n.root, "renamed", set3{mode: 0o777})
	if st := n.nfs3.gets(t, nfs3Rename, entry3(n.root, "marked"), entry3(dir, "before")); st != nfsOK {
		t.Fatalf("a RENAME before the directory was marked: status %d, want NFS3_OK", st)
	}
	s := n.connect(t, 16).signedIn(t).on(t, n.sh)
	holder := s.opens(t, smbCreateBody(`renamed\before`, smbReadOnly, smbExisting, smbDirectory))
	s.opens(t, smbCreateBody(`renamed\before`, smbReadAndDelete, smbExisting, smbDirectory|smbDeleteOnClose)).ends(t)

	marked := n.nfs3.lookup(t, dir, "before")
	if st := n.nfs3.gets(t, nfs3Rename, entry3(dir, "before"), entry3(dir, "after")); st != nfs3ErrAcces {
		t.Errorf("a RENAME of a directory marked for deletion: status %d, want NFS3ERR_ACCES", st)
	}
	if st := n.nfs3.gets(t, nfs3Create, entry3(marked, "late"), xdrWords(nfs3Guarded), set3{mode: 0o666}.sattr3()); st != nfs3ErrAcces {
		t.Errorf("a CREATE in a directory marked for deletion: status %d, want NFS3ERR_ACCES", st)
	}
	holder.ends(t)
	for _, name := range []string{"before", "after"} {
		if st := n.nfs3.gets(t, nfs3Lookup, entry3(dir, name)); st != nfs3ErrNoEnt {
			t.Errorf("a LOOKUP of %q once the last open is closed: status %d, want NFS3ERR_NOENT", name, st)
		}
	}
}

// "§11.3 read-only marker" of RFC 21 section 13: a file and an empty directory that SMB marks
// read-only refuse NFSv3's and NFSv4's writes, cuts and removals as a mode would, and still
// let the file be read and renamed and a file be made in the directory. SMB clears the marker,
// and each call succeeds. Catches a marker that SMB alone obeys.
func TestAReadOnlyMarkerSetOverSMBHoldsOverNFS(t *testing.T) {
	n := newCrossNode(t)
	s := n.connect(t, 16).signedIn(t).on(t, n.sh)
	anonymous := make([]byte, 16) // the stateid of no open (RFC 8881 section 8.2.3)
	cut := func(size uint64) []byte {
		var w nfswire.Writer
		for range 3 { // mode, uid, gid
			w.Uint32(0)
		}
		w.Uint32(1)
		w.Uint64(size)
		for range 3 { // atime, mtime, guard
			w.Uint32(0)
		}
		return w.Bytes()
	}
	type call struct {
		what string
		does func(t *testing.T, name string, fh vfs.Handle) uint32
	}
	for _, v := range []struct {
		name    string
		refused uint32
		calls   []call
		removes func(t *testing.T, proc uint32, name string) uint32
	}{
		{"NFSv3", nfs3ErrAcces, []call{
			{"a WRITE", func(t *testing.T, _ string, fh vfs.Handle) uint32 { return n.writes3(t, fh, 0, []byte("over NFS")) }},
			{"a SETATTR of the size", func(t *testing.T, _ string, fh vfs.Handle) uint32 {
				return n.nfs3.gets(t, procSetattr, xdrOpaque(fh), cut(4))
			}},
		}, func(t *testing.T, proc uint32, name string) uint32 { return n.nfs3.gets(t, proc, entry3(n.root, name)) }},
		{"NFSv4", nfs4Access, []call{
			{"a WRITE", func(t *testing.T, _ string, fh vfs.Handle) uint32 {
				return n.writes4(t, fh, anonymous, []byte("over NFS"))
			}},
			{"a SETATTR of the size", func(t *testing.T, _ string, fh vfs.Handle) uint32 {
				st, _ := n.nfs4.do(t, "SETATTR", putFH(fh), setattrSize4(anonymous, 4))
				return st
			}},
			{"an OPEN for write", func(t *testing.T, _ string, fh vfs.Handle) uint32 {
				st, open := n.opens4(t, fh, openShareWrite, 0)
				if st == nfsOK {
					n.closes4(t, fh, open)
				}
				return st
			}},
		}, func(t *testing.T, _ uint32, name string) uint32 { return n.removes4(t, n.root, name) }},
	} {
		t.Run(v.name, func(t *testing.T) {
			file, dir := v.name+"-file", v.name+"-dir"
			fh := n.nfs3.makes(t, nfs3Create, n.root, file, set3{mode: 0o666})
			dh := n.nfs3.makes(t, nfs3Mkdir, n.root, dir, set3{mode: 0o777})
			if st := n.writes3(t, fh, 0, []byte("before the marker")); st != nfsOK {
				t.Fatalf("a WRITE before the marker: status %d, want NFS3_OK", st)
			}
			each := func(when string, want uint32) {
				t.Helper()
				for _, c := range v.calls {
					if st := c.does(t, file, fh); st != want {
						t.Errorf("%s of a file %s: status %d, want %d", c.what, when, st, want)
					}
				}
				for name, proc := range map[string]uint32{file: nfs3Remove, dir: nfs3Rmdir} {
					if st := v.removes(t, proc, name); st != want {
						t.Errorf("the removal of %s %s: status %d, want %d", name, when, st, want)
					}
				}
			}

			s.marked(t, file, smbMarkReadOnly)
			s.marked(t, dir, smbMarkReadOnly)
			each("marked read-only", v.refused)
			if st, got, err := n.nfs3.read(durWithin(t), fh, 0, 32); err != nil || st != nfsOK || string(got) != "before the marker" {
				t.Errorf("a READ of the marked file: status %d, %q, %v; want what was written before", st, got, err)
			}
			for _, names := range [][2]string{{file, "aside"}, {"aside", file}} {
				if st := n.nfs3.gets(t, nfs3Rename, entry3(n.root, names[0]), entry3(n.root, names[1])); st != nfsOK {
					t.Errorf("a RENAME of the marked file from %s to %s: status %d, want NFS3_OK", names[0], names[1], st)
				}
			}
			n.nfs3.makes(t, nfs3Create, dh, "inside", set3{mode: 0o666})
			if st := n.nfs3.gets(t, nfs3Remove, entry3(dh, "inside")); st != nfsOK {
				t.Errorf("the removal of a file in the marked directory: status %d, want NFS3_OK", st)
			}

			s.marked(t, file, smbMarkNormal)
			s.marked(t, dir, smbMarkNormal)
			each("whose marker SMB cleared", nfsOK)
		})
	}
}

// lookup is the handle of name in dir (RFC 1813 section 3.3.3).
func (v *v3Client) lookup(t *testing.T, dir vfs.Handle, name string) vfs.Handle {
	t.Helper()
	st, r, err := v.call(durWithin(t), nfs3Lookup, entry3(dir, name))
	if err != nil || st != nfsOK {
		t.Fatalf("a LOOKUP of %q: status %d, %v; want NFS3_OK", name, st, err)
	}
	h, err := r.Opaque()
	if err != nil {
		t.Fatalf("the handle of %q: %v", name, err)
	}
	return h
}
