package v4

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The statuses the stateid tests read beside setattr_test.go's, written from
// RFC 8881 section 15.1.
const (
	statusStaleStateid = 10023
	statusOldStateid   = 10024
)

// onSession is the administrator's call on session s of a client it confirms
// as name, as a member after SEQUENCE makes it.
func onSession(t *testing.T, rn *adaptertest.Runner, name string, s uint64) vfs.Call {
	t.Helper()
	c := rn.Mem.Admin()
	c.Client = seed(t, rn, c, name, [8]byte{1}, nil)
	c.Session = vfs.SessionRef{ID: s}
	return c
}

// opened opens h for read and write through the service, for c's owner of
// opens "oo", and answers the open's reference.
func opened(t *testing.T, rn *adaptertest.Runner, c vfs.Call, h vfs.Handle) vfs.OpenRef {
	t.Helper()
	r, err := rn.Mem.Open(t.Context(), c, vfs.OpenRequest{
		H: h, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData,
		Owner: vfs.LockOwner{Client: c.Client, Name: []byte("oo")},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return r.Ref
}

// quote is the stateid4 a client quotes for ref, spelled by hand from RFC 21
// section 5.2's layout rather than by the code under test: the seqid, then
// other's tag and instance byte, the shard and the token, big-endian.
func quote(ref vfs.StateRef) []byte {
	b := words(ref.Seq)
	b = append(b, byte(ref.Type)|ref.Instance<<3, byte(ref.Shard>>16), byte(ref.Shard>>8), byte(ref.Shard))
	return binary.BigEndian.AppendUint64(b, ref.Token)
}

// setMode is a SETATTR of mode 0600 under the stateid quoted.
func setMode(quoted []byte) []byte { return append(quoted, fattrVals(words(0o600), bitMode)...) }

// stateidLine is one line of testdata/stateids.golden.
type stateidLine struct {
	s     stateid4
	names string      // anonymous, bypass, current, bad, or the reference's kind
	ref   vfs.OpenRef // the reference a kind names, its handle unset
}

// stateidLines reads testdata/stateids.golden.
func stateidLines(t testing.TB) []stateidLine {
	t.Helper()
	data, err := os.ReadFile("testdata/stateids.golden")
	if err != nil {
		t.Fatal(err)
	}
	num := func(line, s string, bits int) uint64 {
		n, err := strconv.ParseUint(s, 16, bits)
		if err != nil {
			t.Fatalf("stateids.golden: %q: %v", line, err)
		}
		return n
	}
	kinds := map[string]struct {
		kind vfs.RefKind
		typ  vfs.StateType
	}{
		"opened": {vfs.RefOpened, vfs.StateOpen}, "locked": {vfs.RefLocked, vfs.StateLock}, "delegated": {vfs.RefDelegated, vfs.StateGrant},
	}
	var lines []stateidLine
	for line := range strings.SplitSeq(string(data), "\n") {
		if line, _, _ = strings.Cut(line, "#"); strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Fields(line)
		other, err := hex.DecodeString(f[1])
		if len(f) < 3 || err != nil || len(other) != len(stateid4{}.Other) {
			t.Fatalf("stateids.golden: %q is not a seqid, an other and what it names", line)
		}
		l := stateidLine{s: stateid4{Seqid: uint32(num(line, f[0], 32))}, names: f[2]}
		copy(l.s.Other[:], other)
		if k, ok := kinds[l.names]; ok {
			if len(f) != 7 {
				t.Fatalf("stateids.golden: %q names a reference without its shard, instance, token and seqid", line)
			}
			l.ref = vfs.OpenRef{Kind: k.kind, State: vfs.StateRef{
				Type: k.typ, Shard: vfs.ShardID(num(line, f[3], 24)), Instance: uint8(num(line, f[4], 5)),
				Token: num(line, f[5], 64), Seq: uint32(num(line, f[6], 32)),
			}}
		} else if len(f) != 3 {
			t.Fatalf("stateids.golden: %q names %q, which the test does not know", line, l.names)
		}
		lines = append(lines, l)
	}
	if len(lines) == 0 {
		t.Fatal("stateids.golden holds no line")
	}
	return lines
}

// Each stateid of testdata/stateids.golden names, at every minor version and
// for an operation that changes data and one that does not, the reference the
// golden table gives it, the current filehandle in it, or errBadStateid; the
// current stateid names the one a member before it set, from NFSv4.1 alone.
// A reference the codec read goes back, as a member returns it, to the same
// stateid, which becomes the current one beside the filehandle the member
// set (RFC 21 sections 5.2 and 11.6, RFC 8881 section 16.2.3.1.2).
func TestEachStateidNamesItsReference(t *testing.T) {
	fh := vfs.Handle("the current file")
	set := stateid4{Seqid: 7, Other: [12]byte{0x01, 0x00, 0x00, 0x2a, 0, 0, 0, 0, 0, 0, 0, 0x2b}}
	setRef := vfs.OpenRef{Kind: vfs.RefOpened, State: vfs.StateRef{Type: vfs.StateOpen, Shard: 0x2a, Token: 0x2b, Seq: 7}, Handle: fh}
	request := func(minor core.Version, cur *stateid4) *core.Request {
		st := &protocol.State{Cur: protocol.Current{FH: fh}}
		if cur != nil {
			st.Cur.Stateid, st.Cur.HasStateid = protocol.Stateid(*cur), true
		}
		return &core.Request{Version: minor, State: st}
	}
	for _, l := range stateidLines(t) {
		for minor := range core.Version(lastMinor + 1) {
			for _, changes := range []bool{false, true} {
				for _, cur := range []*stateid4{nil, &set} {
					want, wantErr := l.ref, error(nil)
					want.Handle = fh
					switch l.names {
					case "anonymous":
						want = vfs.Anonymous(fh)
					case "bypass":
						want = vfs.Anonymous(fh)
						if changes {
							want, wantErr = vfs.OpenRef{}, errBadStateid
						}
					case "current":
						want, wantErr = vfs.OpenRef{}, errBadStateid
						if minor >= 1 && cur != nil {
							want, wantErr = setRef, nil
						}
					case "bad":
						want, wantErr = vfs.OpenRef{}, errBadStateid
					}
					got, err := openRef(request(minor, cur), l.s, changes)
					if !errors.Is(err, wantErr) || (err == nil) != (wantErr == nil) || !reflect.DeepEqual(got, want) {
						t.Errorf("minor %d, changes data %v, current set %v: %x names %+v, %v; want %+v, %v", minor, changes, cur != nil, l.s, got, err, want, wantErr)
					}
				}
			}
		}
		if l.ref.Kind == 0 {
			continue
		}
		r := request(1, nil)
		r.State.(*protocol.State).Cur.FH = vfs.Handle("the file before")
		back, err := setStateid(r, fh, l.ref.State)
		if cur := r.State.(*protocol.State).Cur; err != nil || back != l.s || cur.Stateid != protocol.Stateid(l.s) || !cur.HasStateid || !bytes.Equal(cur.FH, fh) || r.Level&core.NeedsFH == 0 {
			t.Errorf("%+v goes back to %x, %v, current %+v, level %v; want %x, the current stateid on %q", l.ref.State, back, err, cur, r.Level, l.s, fh)
		}
	}
}

// A state reference no stateid spells, which the service never returns,
// answers an error the members' table maps to the fault and leaves the
// current filehandle and stateid as they were; it never reaches the reply as
// an argument the client sent wrong.
func TestAReferenceNoStateidSpellsIsTheFault(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	c := newCompound(t, rn, rn.Mem.Admin(), 1)
	c.state().Cur = protocol.Current{FH: vfs.Handle("before")}
	for _, ref := range []vfs.StateRef{{Type: vfs.StateWatch, Token: 1}, {Type: vfs.StateOpen, Shard: 1 << 24, Token: 1}, {Type: vfs.StateOpen, Instance: 32, Token: 1}} {
		_, err := setStateid(c.r, vfs.Handle("after"), ref)
		if s, _, _, _ := c.members.Errors.Map(err, c.members.Ops[opSetAttr], 1); err == nil || s != statusFault {
			t.Errorf("%+v: %v, mapped to %d; want an error mapped to the fault, %d", ref, err, s, statusFault)
		}
		if cur := c.state().Cur; string(cur.FH) != "before" || cur.HasStateid {
			t.Errorf("%+v: the current filehandle and stateid became %+v", ref, cur)
		}
	}
}

// An open, a lock state and a delegation the service minted each reach it,
// quoted on a SETATTR, as the reference their stateid names, its type, shard,
// instance bits, token and seqid all carried and the current filehandle in
// it, as the change's open (RFC 21 section 5.2 rule 1).
func TestAStateidReachesTheServiceAsItsReference(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx := t.Context()
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	d := newFile(t, rn, "d", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	c := onSession(t, rn, "c", 1)
	open := opened(t, rn, c, f)
	locked, err := rn.Mem.Lock(ctx, c, open, vfs.LockReq{
		Owner:  vfs.LockOwner{Client: c.Client, Name: []byte("lo")},
		Ranges: []vfs.LockRange{{ByteRange: vfs.ByteRange{Offset: 0, Length: 1}, Exclusive: true}},
	})
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	r, err := rn.Mem.Open(ctx, c, vfs.OpenRequest{H: d, Disposition: vfs.OpenExisting, Access: vfs.ReadData, Want: vfs.GrantRead,
		Owner: vfs.LockOwner{Client: c.Client, Name: []byte("oo")}})
	if err != nil || r.Grant == nil {
		t.Fatalf("an open asking a read delegation answered %+v, %v", r.Grant, err)
	}
	delegated := vfs.Delegated(r.Grant.ID, d)
	delegated.State.Seq = 1
	for _, w := range []struct {
		name string
		h    vfs.Handle
		ref  vfs.OpenRef
	}{
		{"an open", f, open},
		{"a lock state", f, vfs.OpenRef{Kind: vfs.RefLocked, State: locked, Handle: f}},
		{"a delegation", d, delegated},
	} {
		member(t, rn, c, 1, w.h, codeSetAttr, setMode(quote(w.ref.State)), setattrDue)
		calls := rn.Rec.Calls()
		if len(calls) != 1 || calls[0].Open == nil || !reflect.DeepEqual(*calls[0].Open, w.ref) {
			t.Errorf("%s: the SetAttr record is %+v, want the change made through %+v", w.name, calls, w.ref)
		}
	}
}

// READ and WRITE pass the reference their stateid names to the service, as
// SETATTR does: under the open's seqid each is served, under an older one,
// which only the service can judge, each is NFS4ERR_OLD_STATEID, and the
// Write the service records is made through that reference, the current
// filehandle in it (RFC 21 section 5.2 rules 1 and 3).
func TestReadAndWritePassTheirStateidsReference(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	c := onSession(t, rn, "c", 1)
	opened(t, rn, c, f)
	open := opened(t, rn, c, f) // the owner's open of f again: its seqid raised to 2
	older := open
	older.State.Seq = 1
	for _, w := range []struct {
		name string
		ref  vfs.OpenRef
		want uint32
	}{
		{"the open's seqid", open, statusOK},
		{"an older seqid", older, statusOldStateid},
	} {
		if got := member(t, rn, c, 1, f, codeRead, readArgsOf(quote(w.ref.State), 0, 4), adaptertest.Expect{}); statusOf(got) != w.want {
			t.Errorf("%s: READ answered %x, want status %d", w.name, got, w.want)
		}
		got := member(t, rn, c, 1, f, codeWrite, writeArgsOf(quote(w.ref.State), 0, unstable, []byte("d")), writeDue)
		if calls := rn.Rec.Calls(); statusOf(got) != w.want || len(calls) != 1 || calls[0].Open == nil || !reflect.DeepEqual(*calls[0].Open, w.ref) {
			t.Errorf("%s: WRITE answered %x, the record %+v; want status %d through %+v", w.name, got, calls, w.want, w.ref)
		}
	}
}

// A stateid reaches the service with its seqid and its bytes as quoted, and
// the current filehandle, so the service judges it: the open's seqid and 0,
// the current one, set the file; an older seqid is NFS4ERR_OLD_STATEID, by
// distance, so all ones against the open's 1 is older; a newer one, a shard
// byte changed, another file's open and another client's are
// NFS4ERR_BAD_STATEID, each leaving the file as it was and attrsset empty
// (RFC 21 section 5.2 rules 1, 3 and 4, RFC 14 section 2.11).
func TestTheServiceJudgesTheQuotedStateid(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	g := newFile(t, rn, "g", vfs.CreateArgs{Kind: vfs.CreateRegular})
	fresh := newFile(t, rn, "fresh", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	c := onSession(t, rn, "c", 1)
	opened(t, rn, c, f)
	upgraded := opened(t, rn, c, f).State // the owner's open of f again: its seqid raised to 2
	if upgraded.Seq != 2 {
		t.Fatalf("the open of f again answered seqid %d, want 2", upgraded.Seq)
	}
	at := func(seq uint32) []byte { s := upgraded; s.Seq = seq; return quote(s) }
	mangled := upgraded
	mangled.Shard ^= 1
	theirs := opened(t, rn, onSession(t, rn, "d", 2), f).State
	onG := opened(t, rn, c, g).State
	first := opened(t, rn, c, fresh).State
	first.Seq = 0xffffffff
	for _, w := range []struct {
		name   string
		h      vfs.Handle
		quoted []byte
		want   uint32
	}{
		{"the open's seqid", f, at(2), statusOK},
		{"seqid 0", f, at(0), statusOK},
		{"an older seqid", f, at(1), statusOldStateid},
		{"a newer seqid", f, at(3), statusBadStateid},
		{"all ones against seqid 1", fresh, quote(first), statusOldStateid},
		{"a shard byte changed", f, quote(mangled), statusBadStateid},
		{"another file's open", f, quote(onG), statusBadStateid},
		{"another client's open", f, quote(theirs), statusBadStateid},
	} {
		setFile(t, rn, w.h, vfs.Attrs{}.WithMode(0o644))
		got := member(t, rn, c, 1, w.h, codeSetAttr, setMode(w.quoted), setattrDue)
		if w.want == statusOK {
			if s := statusOf(got); s != statusOK || file(t, rn, w.h).Mode != 0o600 {
				t.Errorf("%s: SETATTR answered %d, mode %o; want NFS4_OK and 600", w.name, s, file(t, rn, w.h).Mode)
			}
			continue
		}
		if want := append(opHead(codeSetAttr, w.want), words(0)...); !bytes.Equal(got, want) {
			t.Errorf("%s: SETATTR answered %x, want %x", w.name, got, want)
		}
		if m := file(t, rn, w.h).Mode; m != 0o644 {
			t.Errorf("%s: mode %o after the refusal, want 644", w.name, m)
		}
	}
}

// A stateid whose state its shard lost is NFS4ERR_STALE_STATEID when its
// grace-instance bits name an instance before the shard's, after the service
// restarted and its grace ended, and NFS4ERR_BAD_STATEID with the current
// instance's bits: the bits reach the lookup as quoted (RFC 21 section 5.2
// rule 1).
func TestAStateidOfALostInstanceIsStale(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	lost := opened(t, rn, onSession(t, rn, "c", 1), f).State
	mem := rn.Mem.Restart(t)
	faults := vfstest.Faults(mem)
	rn = &adaptertest.Runner{Mem: mem, Faults: faults, Rec: vfstest.RecordMutations(faults)}
	mem.Clock.Advance(leaseSeconds*time.Second + time.Second) // past the grace the restart began
	c := onSession(t, rn, "d", 1)
	now := opened(t, rn, c, f).State.Instance
	if now == lost.Instance {
		t.Fatalf("the restart left the shard's instance bits at %d", now)
	}
	current := lost
	current.Instance = now
	for _, w := range []struct {
		name string
		ref  vfs.StateRef
		want uint32
	}{
		{"an earlier instance's bits", lost, statusStaleStateid},
		{"the current instance's bits", current, statusBadStateid},
	} {
		got := member(t, rn, c, 1, f, codeSetAttr, setMode(quote(w.ref)), setattrDue)
		if want := append(opHead(codeSetAttr, w.want), words(0)...); !bytes.Equal(got, want) {
			t.Errorf("%s: SETATTR answered %x, want %x", w.name, got, want)
		}
	}
}

// From NFSv4.1 the current stateid is the one a member before it set, which
// reaches the service as that open; after SetFH alone it is
// NFS4ERR_BAD_STATEID with no call. Under NFSv4.0 its bytes are an ordinary
// stateid's, other zero beside seqid 1, NFS4ERR_BAD_STATEID with no call
// whatever a member set (RFC 21 section 5.2).
func TestTheCurrentStateidIsTheOneAMemberSet(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	c := onSession(t, rn, "c", 1)
	open := opened(t, rn, c, f)
	refused := append(opHead(codeSetAttr, statusBadStateid), words(0)...)

	v41 := newCompound(t, rn, c, 1)
	protocol.SetFH(v41.r, f)
	if got := nfsharness.Member(t, rn, v41.members, codeSetAttr, v41.r, setMode(stateid(1, 0)), setattrRefused); !bytes.Equal(got, refused) {
		t.Errorf("NFSv4.1, after SetFH alone: SETATTR answered %x, want %x", got, refused)
	}
	if _, err := setStateid(v41.r, f, open.State); err != nil {
		t.Fatal(err)
	}
	got := nfsharness.Member(t, rn, v41.members, codeSetAttr, v41.r, setMode(stateid(1, 0)), setattrDue)
	if calls := rn.Rec.Calls(); statusOf(got) != statusOK || len(calls) != 1 || calls[0].Open == nil || !reflect.DeepEqual(*calls[0].Open, open) {
		t.Errorf("NFSv4.1, after a member set the open's stateid: SETATTR answered %x, the record %+v; want NFS4_OK through %+v", got, calls, open)
	}

	v40 := newCompound(t, rn, rn.Mem.Admin(), 0)
	if _, err := setStateid(v40.r, f, open.State); err != nil {
		t.Fatal(err)
	}
	if got := nfsharness.Member(t, rn, v40.members, codeSetAttr, v40.r, setMode(stateid(1, 0)), setattrRefused); !bytes.Equal(got, refused) {
		t.Errorf("NFSv4.0, after a member set a stateid: SETATTR answered %x, want %x", got, refused)
	}
}
