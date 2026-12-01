package v3

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// replyBody is a golden reply past its RPC header, from its nfsstat3 on:
// xid, REPLY, MSG_ACCEPTED, an AUTH_NONE verifier and SUCCESS come first.
func replyBody(t *testing.T, name string) []byte {
	t.Helper()
	return bytes.Clone(vector(t, name)[24:])
}

// put writes w big-endian at word i of b, counted from the nfsstat3.
func put(b []byte, i int, w ...uint32) []byte {
	copy(b[4*i:], words(w...))
	return b
}

// setQuota sets the share-wide hard limit on bytes and files, 0 for none, and
// answers the quota's new version.
func (g *rig) setQuota(t *testing.T, bytes, files int64, version uint64) uint64 {
	t.Helper()
	var q vfs.Quota
	q.Hard.Bytes, q.Hard.Files = bytes, files
	v, err := g.rn.Mem.Store.Store.ControlPlane().SetQuota(t.Context(), g.rn.Mem.Store.Share.ID, q, version)
	if err != nil {
		t.Fatalf("SetQuota: %v", err)
	}
	return v
}

// Each of FSSTAT, FSINFO and PATHCONF decodes knfsd's captured call, or the
// RFC 1813 vector where no capture has one, to its handle, every byte taken.
func TestFSCallsDecode(t *testing.T) {
	for _, name := range []string{"rfc-nfs3-fsstat-call", "knfsd-nfs3-nfs3-fsinfo-call", "knfsd-nfs3-nfs3-pathconf-call"} {
		b := args(t, name)
		var a fsroot3Args
		if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
			t.Fatalf("%s decoded %d of %d bytes: %v", name, n, len(b), err)
		}
		if want := []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}; !bytes.Equal(a.Object.Data, want) {
			t.Errorf("%s's handle decoded as %x, want %x", name, a.Object.Data, want)
		}
	}
}

// FSSTAT answers a share-wide quota's limits as its totals and what is left
// of them as free and available, against the RFC 1813 vector; without a
// quota, 2^63 - 1 and that less usage; with usage above a lowered limit, 0
// free, never a count wrapped past the limit.
func TestFsstatAnswersTheQuota(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	g.create(t, root, "a", vfs.CreateArgs{Kind: vfs.CreateRegular})
	g.create(t, root, "b", vfs.CreateArgs{Kind: vfs.CreateDir}) // with the root, 3 files
	args := &fsroot3Args{Object: nfsFH3{Data: root}}
	const unlimited = 1<<63 - 1

	got := g.call(t, procFsstat, args, adaptertest.Expect{})
	want := append(words(0, 0), hyper(unlimited)...)
	for _, v := range []uint64{unlimited, unlimited, unlimited, unlimited - 3, unlimited - 3} {
		want = append(want, hyper(v)...)
	}
	want = append(want, words(0)...)
	if !bytes.Equal(got, want) {
		t.Errorf("FSSTAT with no quota answered\n%x\nwant\n%x", got, want)
	}

	v := g.setQuota(t, 1<<30, 1000, 0)
	if got, want := g.call(t, procFsstat, args, adaptertest.Expect{}), replyBody(t, "rfc-nfs3-fsstat-reply"); !bytes.Equal(got, want) {
		t.Errorf("FSSTAT under a quota answered\n%x\nthe vector holds\n%x", got, want)
	}

	g.setQuota(t, 1<<30, 2, v)
	got = g.call(t, procFsstat, args, adaptertest.Expect{})
	want = put(replyBody(t, "rfc-nfs3-fsstat-reply"), 8, 0, 2, 0, 0, 0, 0)
	if !bytes.Equal(got, want) {
		t.Errorf("FSSTAT with 3 files under a limit of 2 answered\n%x\nwant 0 files free\n%x", got, want)
	}
}

// FSINFO answers RFC 21 section 2.3's sizes and the share's time granularity
// and properties, against knfsd's captured reply, which differs in two
// fields: knfsd prefers 1 MiB directory reads where this server prefers 64
// KiB, and keeps time to the second where the share keeps it to the
// nanosecond.
func TestFsinfoAnswersTheFixedSizes(t *testing.T) {
	g := newRig(t)
	got := g.call(t, procFsinfo, &fsroot3Args{Object: nfsFH3{Data: g.rn.Mem.Store.Root}}, adaptertest.Expect{})
	want := replyBody(t, "knfsd-nfs3-nfs3-fsinfo-reply")
	put(want, 8, 64<<10) // dtpref
	put(want, 11, 0, 1)  // time_delta: 1 ns
	if !bytes.Equal(got, want) {
		t.Errorf("FSINFO answered\n%x\nwant\n%x", got, want)
	}
}

// pathconfAnswers runs PATHCONF on the root of the share newMem builds and
// checks it against knfsd's captured reply, which differs in two fields: no
// link limit but 2^32 - 1 where knfsd's filesystem has 255, and no_trunc, a
// long name refused rather than cut, where knfsd leaves it unset.
func pathconfAnswers(t *testing.T, newMem func(*testing.T) *memory.Service, caseInsensitive uint32) {
	g := newRigOver(t, newMem)
	got := g.call(t, procPathconf, &fsroot3Args{Object: nfsFH3{Data: g.rn.Mem.Store.Root}}, adaptertest.Expect{})
	want := replyBody(t, "knfsd-nfs3-nfs3-pathconf-reply")
	put(want, 2, 1<<32-1) // linkmax
	put(want, 4, 1)       // no_trunc
	put(want, 6, caseInsensitive)
	if !bytes.Equal(got, want) {
		t.Errorf("PATHCONF answered\n%x\nwant\n%x", got, want)
	}
}

// PATHCONF on a case-sensitive share answers case_insensitive unset and
// case_preserving set.
func TestPathconfAnswersACaseSensitiveShare(t *testing.T) { pathconfAnswers(t, memory.New, 0) }

// PATHCONF on a case-insensitive share answers case_insensitive.
func TestPathconfAnswersACaseInsensitiveShare(t *testing.T) {
	pathconfAnswers(t, memory.NewCaseInsensitive, 1)
}

// Each of FSSTAT, FSINFO and PATHCONF makes its StatFS of the handle as sent,
// so a handle with one byte changed is NFS3ERR_STALE, with its post_op_attr
// absent.
func TestFSProceduresRefuseAStaleHandle(t *testing.T) {
	g := newRig(t)
	stale := bytes.Clone(g.rn.Mem.Store.Root)
	stale[len(stale)-1] ^= 1
	for _, proc := range []uint32{procFsstat, procFsinfo, procPathconf} {
		got := g.call(t, proc, &fsroot3Args{Object: nfsFH3{Data: stale}}, adaptertest.Expect{})
		if want := words(70, 0); !bytes.Equal(got, want) { // NFS3ERR_STALE, no attributes
			t.Errorf("procedure %d on a stale handle answered %x, want %x", proc, got, want)
		}
	}
}
