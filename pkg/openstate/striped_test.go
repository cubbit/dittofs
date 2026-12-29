package openstate

import "testing"

// The references and the IDs of one share's opens spread over the parts, and a walk of
// the references meets each once. Catches a split by the shard, which puts every file
// of a share back on one mutex, and a walk that passes a part by, whose client would
// keep state after its end.
func TestTheIndexIsSplitByOpen(t *testing.T) {
	const opens, most = 1024, 128 // four opens to a part, were they even
	f := newFixture(t)
	a := f.caller(t, smbMachine("pc-a"))
	want := map[refKey]int{}
	for range opens {
		o := f.mustOpen(t, a, anyFile(), OpenRequest{Access: rd, Session: s1})
		want[refKey{o.Ref.Shard, o.Ref.Token}] = 1
	}
	for k := range f.refs.all() {
		want[k]--
	}
	for k, n := range want {
		if n != 0 {
			t.Errorf("a walk meets %+v %d times, want once", k, 1-n)
		}
	}
	refs, ids := 0, 0
	for i := range f.refs.parts {
		refs += min(1, len(f.refs.parts[i].m))
		ids += min(1, len(f.Table.byID.parts[i].m))
	}
	if refs < most || ids < most {
		t.Errorf("%d opens of one share are on %d parts by reference and %d by ID, want most of the 256", opens, refs, ids)
	}
}
