package v4

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"reflect"
	"runtime"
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
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The statuses the stateid tests read beside setattr_test.go's, written from
// RFC 8881 section 15.1.
const (
	statusStaleStateid = 10023
	statusOldStateid   = 10024
)

// RFC 21 section 5.2's layout of a stateid's other, by which the tests spell
// and read one by hand rather than through the codec under test: byte 0
// holds the type tag in its low otherTagBits and the grace instance's low
// otherInstanceBits above them; the shard, otherShardBits wide, fills the
// bytes before otherTokenAt and the token the rest, each big-endian.
const (
	otherTagBits      = 3
	otherTagMask      = 1<<otherTagBits - 1
	otherInstanceBits = 5
	otherShardBits    = 24
	otherTokenAt      = 4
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
// other, the shard written below the token with its high byte, zero below
// the shard limit, then taken by the tag and instance.
func quote(ref vfs.StateRef) []byte {
	var other [len(stateid4{}.Other)]byte
	binary.BigEndian.PutUint32(other[:otherTokenAt], uint32(ref.Shard))
	other[0] = byte(ref.Type) | ref.Instance<<otherTagBits
	binary.BigEndian.PutUint64(other[otherTokenAt:], ref.Token)
	return append(words(ref.Seq), other[:]...)
}

// setCurrent makes ref's stateid, quoted by hand, r's current one, as a
// member before that returned it would.
func setCurrent(t *testing.T, r *core.Request, ref vfs.StateRef) {
	t.Helper()
	var s stateid4
	if _, err := s.DecodeWire(quote(ref), 0); err != nil {
		t.Fatal(err)
	}
	cur := &r.State.(*protocol.State).Cur
	cur.Stateid, cur.HasStateid = protocol.Stateid(s), true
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
				Type: k.typ, Shard: vfs.ShardID(num(line, f[3], otherShardBits)), Instance: uint8(num(line, f[4], otherInstanceBits)),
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
// current stateid names, from NFSv4.1 alone, the one a member before it set
// with its seqid zeroed, and is errBadStateid where none is set or the one
// set is a special stateid. A reference the golden table gives spells back
// through pkg/vfs's codec to the same stateid (RFC 21 sections 5.2 and 11.6,
// RFC 8881 section 8.2.3).
func TestEachStateidNamesItsReference(t *testing.T) {
	fh := vfs.Handle("the current file")
	set := stateid4{Seqid: 7, Other: [12]byte{0x01, 0x00, 0x00, 0x2a, 0, 0, 0, 0, 0, 0, 0, 0x2b}}
	setRef := vfs.OpenRef{Kind: vfs.RefOpened, State: vfs.StateRef{Type: vfs.StateOpen, Shard: 0x2a, Token: 0x2b}, Handle: fh}
	invalid := stateid4{Seqid: math.MaxUint32} // RFC 8881's invalid stateid, other zero
	currents := []struct {
		name  string
		s     *stateid4
		names bool // the current stateid names the one set
	}{
		{"none", nil, false},
		{"an open's", &set, true},
		{"the anonymous stateid", &anonymousStateid, false},
		{"the invalid stateid", &invalid, false},
		{"the bypass stateid", &bypassStateid, false},
	}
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
				for _, cur := range currents {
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
						if minor >= 1 && cur.names {
							want, wantErr = setRef, nil
						}
					case "bad":
						want, wantErr = vfs.OpenRef{}, errBadStateid
					}
					got, err := openRef(request(minor, cur.s), l.s, changes)
					if !errors.Is(err, wantErr) || (err == nil) != (wantErr == nil) || !reflect.DeepEqual(got, want) {
						t.Errorf("minor %d, changes data %v, current %s: %x names %+v, %v; want %+v, %v", minor, changes, cur.name, l.s, got, err, want, wantErr)
					}
				}
			}
		}
		if l.ref.Kind == 0 {
			continue
		}
		if seq, other, err := vfs.EncodeStateID(l.ref.State); err != nil || (stateid4{Seqid: seq, Other: other}) != l.s {
			t.Errorf("%+v spells back as %08x %x, %v; want %x", l.ref.State, seq, other, err, l.s)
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
// SETATTR does: under the open's seqid each is served; under an older one,
// all ones against a seqid of 1 among them, each is NFS4ERR_OLD_STATEID, and
// under a newer one or with a shard byte changed NFS4ERR_BAD_STATEID, which
// only the service can judge; and the Write the service records is made
// through that reference, the current filehandle in it (RFC 21 section 5.2
// rules 1 and 3).
func TestReadAndWritePassTheirStateidsReference(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	fresh := newFile(t, rn, "fresh", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	c := onSession(t, rn, "c", 1)
	opened(t, rn, c, f)
	open := opened(t, rn, c, f) // the owner's open of f again: its seqid raised to 2
	at := func(seq uint32) vfs.OpenRef { r := open; r.State.Seq = seq; return r }
	mangled := open
	mangled.State.Shard ^= 1
	first := opened(t, rn, c, fresh)
	first.State.Seq = 0xffffffff
	for _, w := range []struct {
		name string
		h    vfs.Handle
		ref  vfs.OpenRef
		want uint32
	}{
		{"the open's seqid", f, open, statusOK},
		{"an older seqid", f, at(1), statusOldStateid},
		{"a newer seqid", f, at(3), statusBadStateid},
		{"all ones against seqid 1", fresh, first, statusOldStateid},
		{"a shard byte changed", f, mangled, statusBadStateid},
	} {
		if got := member(t, rn, c, 1, w.h, codeRead, readArgsOf(quote(w.ref.State), 0, 4), adaptertest.Expect{}); statusOf(got) != w.want {
			t.Errorf("%s: READ answered %x, want status %d", w.name, got, w.want)
		}
		got := member(t, rn, c, 1, w.h, codeWrite, writeArgsOf(quote(w.ref.State), 0, unstable, []byte("d")), writeDue)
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

// From NFSv4.1 the current stateid is the one a member before it set, with
// its seqid zeroed: it reaches the service as that open at its current seqid,
// served after another compound's open of the same file raised it. After
// SetFH, which clears the one set, it is NFS4ERR_BAD_STATEID with no call.
// Under NFSv4.0 its bytes are an ordinary stateid's, other zero beside seqid
// 1, NFS4ERR_BAD_STATEID with no call whatever a member set (RFC 8881 section
// 8.2.3, RFC 21 section 5.2).
func TestTheCurrentStateidIsTheOneAMemberSet(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	c := onSession(t, rn, "c", 1)
	open := opened(t, rn, c, f) // seqid 1, as this compound's OPEN answers it
	refused := append(opHead(codeSetAttr, statusBadStateid), words(0)...)

	v41 := newCompound(t, rn, c, 1)
	protocol.SetFH(v41.r, f)
	setCurrent(t, v41.r, open.State)
	protocol.SetFH(v41.r, f)
	if got := nfsharness.Member(t, rn, v41.members, codeSetAttr, v41.r, setMode(stateid(1, 0)), setattrRefused); !bytes.Equal(got, refused) {
		t.Errorf("NFSv4.1, a stateid set and then SetFH: SETATTR answered %x, want %x", got, refused)
	}
	setCurrent(t, v41.r, open.State)
	if up := opened(t, rn, c, f).State; up.Seq != 2 { // another compound's open of f, raising the seqid
		t.Fatalf("the open of f again answered seqid %d, want 2", up.Seq)
	}
	want := open
	want.State.Seq = 0
	got := nfsharness.Member(t, rn, v41.members, codeSetAttr, v41.r, setMode(stateid(1, 0)), setattrDue)
	if calls := rn.Rec.Calls(); statusOf(got) != statusOK || len(calls) != 1 || calls[0].Open == nil || !reflect.DeepEqual(*calls[0].Open, want) {
		t.Errorf("NFSv4.1, after a member set the open's stateid: SETATTR answered %x, the record %+v; want NFS4_OK through %+v", got, calls, want)
	}

	v40 := newCompound(t, rn, rn.Mem.Admin(), 0)
	protocol.SetFH(v40.r, f)
	setCurrent(t, v40.r, open.State)
	if got := nfsharness.Member(t, rn, v40.members, codeSetAttr, v40.r, setMode(stateid(1, 0)), setattrRefused); !bytes.Equal(got, refused) {
		t.Errorf("NFSv4.0, after a member set a stateid: SETATTR answered %x, want %x", got, refused)
	}
}

// Over NFSv4.0, a SETATTR judged as the holder of the open its stateid names,
// as an NFSv4.0 row marks the call, is served while the holder's lease lives;
// once the lease ran out on the service's clock, before a sweep ends the
// client's state, the service answers its client gone and the stateid is
// NFS4ERR_BAD_STATEID, never NFS4ERR_STALE_CLIENTID, the file left as it was
// (RFC 21 sections 5.1 and 11.5).
func TestAStateidOfAnEndedClientIsBad(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx := t.Context()
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	c := rn.Mem.Admin()
	c.Client = seed(t, rn, c, "c", [8]byte{1}, nil)
	first, next := uint32(1), uint32(2)
	r, err := rn.Mem.Open(ctx, c, vfs.OpenRequest{
		H: f, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData,
		Owner: vfs.LockOwner{Client: c.Client, Name: []byte("oo")}, Seqs: vfs.Seqs{Owner: &first},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	open := r.Ref
	if r.Confirm {
		if open.State.Seq, err = rn.Mem.ConfirmOpen(ctx, c, open, vfs.Seqs{Owner: &next}); err != nil {
			t.Fatalf("ConfirmOpen: %v", err)
		}
	}
	held := rn.Mem.Admin()
	held.ByHolder = true
	if got := member(t, rn, held, 0, f, codeSetAttr, setMode(quote(open.State)), setattrDue); statusOf(got) != statusOK || file(t, rn, f).Mode != 0o600 {
		t.Fatalf("while the lease lives: SETATTR answered %x, mode %o; want NFS4_OK and 600", got, file(t, rn, f).Mode)
	}
	setFile(t, rn, f, vfs.Attrs{}.WithMode(0o644))
	// One sweep runs a second before the lease ends and arms the next, which
	// the second past the end does not reach.
	clock, bound := rn.Mem.Clock, time.Now().Add(time.Minute)
	for clock.Pending() == 0 {
		if time.Now().After(bound) {
			t.Fatal("the service armed no sweep")
		}
		runtime.Gosched()
	}
	armed := clock.Armed(memory.SweepEvery)
	clock.Advance(leaseSeconds*time.Second - time.Second)
	select {
	case <-armed:
	case <-time.After(time.Minute):
		t.Fatalf("no sweep armed its next of %v", memory.SweepEvery)
	}
	clock.Advance(2 * time.Second)
	want := append(opHead(codeSetAttr, statusBadStateid), words(0)...)
	if got := member(t, rn, held, 0, f, codeSetAttr, setMode(quote(open.State)), setattrDue); !bytes.Equal(got, want) {
		t.Errorf("once the lease ran out: SETATTR answered %x, want %x", got, want)
	}
	if m := file(t, rn, f).Mode; m != 0o644 {
		t.Errorf("mode %o after the refusal, want 644", m)
	}
}
