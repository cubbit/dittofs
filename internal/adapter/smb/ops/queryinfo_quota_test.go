package ops

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const statusNoMoreEntries core.Status = 0x8000001A

// quotaList is a query for the quotas of the principals list holds (MS-SMB2
// 2.2.37.1).
func quotaList(list []byte) ask {
	return ask{kind: ofQuota, room: wholeRoom, input: le(uint32(0), uint32(len(list)), uint64(0), list)}
}

// quotasOf is a query for the quotas of the principals sids name (MS-FSCC
// 2.4.41.1). Each SID is a multiple of 4 bytes, so no entry is padded.
func quotasOf(sids ...[]byte) ask {
	var list []byte
	for i, sid := range sids {
		next := 0
		if i < len(sids)-1 {
			next = 8 + len(sid)
		}
		list = append(list, le(uint32(next), uint32(len(sid)), sid)...)
	}
	return quotaList(list)
}

// holding is what a principal uses of a share and may, in bytes.
type holding struct {
	used       uint64
	soft, hard int64
	sid        []byte
}

// quotas is what a query for the quotas hs is answered (MS-FSCC 2.4.41), the
// time each last changed not known.
func quotas(hs ...holding) []byte {
	var out []byte
	for i, h := range hs {
		size := 40 + len(h.sid)
		next := (size + 7) &^ 7
		if i == len(hs)-1 {
			next = 0
		}
		out = append(out, le(uint32(next), uint32(len(h.sid)), uint64(0), h.used, h.soft, h.hard, h.sid)...)
		if next != 0 {
			out = append(out, make([]byte, next-size)...)
		}
	}
	return out
}

// limited is an open file of alice's, who has a quota on its share, beside users
// who have none.
type limited struct {
	*described
	*sidRig
	hers holding
}

func newLimited(t *testing.T) *limited {
	t.Helper()
	const soft, hard = 1 << 20, 3 << 20
	f := &limited{described: newDescribed(t)}
	f.sidRig = newSIDRig(t, f.Mem)
	f.change(t, f.described.file, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(f.alice)})
	f.Mem.Limits(t, f.Mem.Store.Share.ID, f.alice, soft, hard)
	f.hers = holding{5000, soft, hard, f.aliceSID} // a file is charged its bytes, not its clusters
	return f
}

// Each principal listed is answered in its place: what it uses, its soft limit
// as the threshold and its hard one as the limit, -1 for one it does not have,
// and zeros for a SID nobody holds, which does not fail the others. One that can
// be given no quota has none, and is not a full disk. Catches the two limits
// swapped, no limit sent as 0, one unknown SID failing the whole list, and a
// principal looked up for the caller, which asks the directory for each SID.
func TestAQuotaQueryAnswersEachPrincipal(t *testing.T) {
	f := newLimited(t)
	carol, nobody := f.sid(t, f.carol), sidBytes(5, 21, 9, 9, 9, 1000)
	admins, root := sidBytes(5, 32, 544), sidBytes(22, 1, 0)
	for _, c := range []struct {
		name  string
		sids  [][]byte
		want  []holding
		calls int
	}{
		{"users and a stranger", [][]byte{nobody, f.aliceSID, carol},
			[]holding{{sid: nobody}, f.hers, {0, -1, -1, carol}}, 2},
		{"those no quota is given to", [][]byte{worldSID, admins, root},
			[]holding{{0, -1, -1, worldSID}, {0, -1, -1, admins}, {0, -1, -1, root}}, 3},
	} {
		status, body := f.asks(t, 0x0311, quotasOf(c.sids...))
		if want := infoBody(quotas(c.want...)); status != 0 || !bytes.Equal(body, want) {
			t.Errorf("%s: status %#x and\n  % x, want success and\n  % x", c.name, uint32(status), body, want)
		}
		if got := strings.Join(f.asked.calls, " "); got != strings.TrimSpace(strings.Repeat("Quota ", c.calls)) || f.asked.finds != len(c.sids) {
			t.Errorf("%s: %d lookups and the calls %q, want one lookup for each and %d of Quota", c.name, f.asked.finds, got, c.calls)
		}
		if f.asked.proven {
			t.Errorf("%s: a principal was looked up for the caller, want a call that carries no identity", c.name)
		}
	}
}

// An answer holds whole entries, as many as the buffer takes, and looks up no
// principal past them; a buffer that takes none is refused with no error data.
// Catches an entry cut at the buffer's end, and every principal looked up for an
// answer that holds one.
func TestAQuotaAnswerHoldsWholeEntries(t *testing.T) {
	f := newLimited(t)
	carol := f.sid(t, f.carol)
	one, both := quotas(f.hers), quotas(f.hers, holding{0, -1, -1, carol})
	for _, c := range []struct {
		name   string
		room   int
		single uint8
		want   []byte
		finds  int
	}{
		{"both", len(both), 0, both, 2},
		{"a byte less than both", len(both) - 1, 0, one, 1},
		{"the first alone", len(one), 0, one, 1},
		{"a byte less than the first", len(one) - 1, 0, nil, 0},
		{"nothing", 0, 0, nil, 0},
		{"both, and one alone asked for", len(both), 1, one, 1},
	} {
		a := quotasOf(f.aliceSID, carol)
		a.room, a.input[0] = uint32(c.room), c.single
		status, body := f.asks(t, 0x0311, a)
		want, answer := core.Status(0), infoBody(c.want)
		if c.want == nil {
			want, answer = statusBufferTooSmall, noData
		}
		if status != want || !bytes.Equal(body, answer) {
			t.Errorf("a buffer that takes %s: status %#x and\n  % x, want %#x and\n  % x", c.name, uint32(status), body, uint32(want), answer)
		}
		if f.asked.finds != c.finds || len(f.asked.calls) != c.finds {
			t.Errorf("a buffer that takes %s: %d lookups and the calls %q, want %d of each", c.name, f.asked.finds, f.asked.calls, c.finds)
		}
	}
}

// A query names at most 1024 principals, though it asks for the first alone. Catches
// a list kept however long a request can make it.
func TestAQuotaQueryNamesSoMany(t *testing.T) {
	f := newLimited(t)
	for _, c := range []struct {
		named int
		want  core.Status
	}{{1024, 0}, {1025, statusInvalidParameter}} {
		a := quotasOf(slices.Repeat([][]byte{f.aliceSID}, c.named)...)
		a.input[0] = 1 // the first alone
		if status, _ := f.asks(t, 0x0311, a); status != c.want {
			t.Errorf("%d principals: status %#x, want %#x", c.named, uint32(status), uint32(c.want))
		}
	}
}

// A query that lists no principal asks for all of a volume's quotas, from the
// first or from a SID it names, and there is none to answer it. Catches a success
// that holds nothing, which a client asks again after.
func TestAQuotaQueryThatListsNobody(t *testing.T) {
	f := newLimited(t)
	from := le(uint32(0), uint32(0), uint32(len(f.aliceSID)), uint32(0), f.aliceSID)
	for name, a := range map[string]ask{"from the first": quotaList(nil), "from a SID": {kind: ofQuota, room: wholeRoom, input: from}} {
		if status, body := f.asks(t, 0x0311, a); status != statusNoMoreEntries || !bytes.Equal(body, noData) {
			t.Errorf("%s: status %#x and % x, want %#x and no data", name, uint32(status), body, uint32(statusNoMoreEntries))
		}
		if f.asked.finds != 0 || len(f.asked.calls) != 0 {
			t.Errorf("%s: %d lookups and the calls %q, want none", name, f.asked.finds, f.asked.calls)
		}
	}
}

// A session that proved nobody is refused before anything is looked up, whatever
// it asks for. Catches a guest answered as a user is.
func TestAGuestReadsNoQuota(t *testing.T) {
	f := newLimited(t)
	f.call.Identity = keyless().Identity
	for name, a := range map[string]ask{"a user's": quotasOf(f.aliceSID), "nobody's": quotasOf(sidBytes(5, 21, 9, 9, 9, 1000)), "every one": quotaList(nil)} {
		if status, body := f.asks(t, 0x0311, a); status != statusAccessDenied || !bytes.Equal(body, noData) {
			t.Errorf("%s: status %#x and % x, want %#x and no data", name, uint32(status), body, uint32(statusAccessDenied))
		}
		if f.asked.finds != 0 || len(f.asked.calls) != 0 {
			t.Errorf("%s: %d lookups and the calls %q, want none", name, f.asked.finds, f.asked.calls)
		}
	}
}

// Input that is no list of principals is refused before any is looked up.
// Catches an entry that points at itself walked for ever, and the bytes past a
// SID's end read as more of it.
func TestAQuotaQueryThatIsNoList(t *testing.T) {
	f := newLimited(t)
	alice, whole := f.aliceSID, quotasOf(f.aliceSID, f.aliceSID)
	size, list := uint32(len(alice)), whole.input[16:]
	stepped := func(next uint32) ask {
		b := slices.Clone(list)
		copy(b, le(next))
		return quotaList(b)
	}
	revised := slices.Clone(alice)
	revised[0] = 2
	for name, a := range map[string]ask{
		"no input":                         {kind: ofQuota, room: wholeRoom},
		"a head cut short":                 {kind: ofQuota, room: wholeRoom, input: whole.input[:15]},
		"a list longer than the input":     {kind: ofQuota, room: wholeRoom, input: le(uint32(0), uint32(len(list)+1), uint64(0), list)},
		"a next entry before this one":     stepped(0xFFFFFFF8),
		"a next entry inside this one":     stepped(4),
		"a next entry past the list":       stepped(uint32(len(list))),
		"a SID past its entry":             quotaList(le(uint32(0), size+4, alice)),
		"a good entry before a bad one":    quotaList(le(8+size, size, alice, uint32(0), size+4, alice)),
		"a SID cut short":                  quotaList(le(uint32(0), size-4, alice)),
		"a SID and more":                   quotasOf(append(slices.Clone(alice), 0, 0, 0, 0)),
		"no SID":                           quotasOf(nil),
		"a SID of another revision":        quotasOf(revised),
		"a SID of sixteen sub-authorities": quotasOf(sidBytes(5, make([]uint32, 16)...)),
	} {
		if status, _ := f.asks(t, 0x0311, a); status != statusInvalidParameter {
			t.Errorf("%s: status %#x, want %#x", name, uint32(status), uint32(statusInvalidParameter))
		}
		if f.asked.finds != 0 || len(f.asked.calls) != 0 {
			t.Errorf("%s: %d lookups and the calls %q, want none", name, f.asked.finds, f.asked.calls)
		}
	}
}

// A principal that could not be looked up, or whose quota the caller may not
// read, fails the query. Catches either answered as one with no quota, which
// says there is room.
func TestAQuotaQueryWhoseLookupFails(t *testing.T) {
	f := newLimited(t)
	for _, c := range []struct {
		op   vfs.Op
		err  error
		want core.Status
	}{
		{vfs.OpFind, &vfs.Delay{Cause: vfs.DelayResources}, statusInsufficientResources},
		{vfs.OpQuota, vfs.ErrAccess, statusAccessDenied},
	} {
		f.Faults.Fail(c.op, c.err)
		if status, body := f.asks(t, 0x0311, quotasOf(f.aliceSID)); status != c.want || !bytes.Equal(body, noData) {
			t.Errorf("a failed %v: status %#x and % x, want %#x and no data", c.op, uint32(status), body, uint32(c.want))
		}
	}
}

// A quota query is answered to a session whose lookups may ask no more. Catches its
// lookups counted, which ask no directory, so a client that lists the principals
// of a volume would lose its access lists.
func TestAQuotaQueryIsHeldToNoLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLimited(t)
		f.asksNoMore()
		if status, _ := f.asks(t, 0x0311, quotasOf(f.aliceSID)); status != 0 {
			t.Errorf("answered %#x, want success", uint32(status))
		}
	})
}
