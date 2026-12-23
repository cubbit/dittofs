package idmap

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/identity"
)

// binSID is the binary form of the canonical SID s.
func binSID(t *testing.T, s string) []byte {
	t.Helper()
	v, err := sid.ParseSIDString(s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	var b bytes.Buffer
	sid.EncodeSID(&b, v)
	return b.Bytes()
}

// IDOfSID gives a binary SID of the directory's domain its formula ID and
// RID, and answers MissOtherDomain for one with trailing bytes, a builtin
// SID and another domain's. Catches a SID decoded loosely, its trailing
// bytes ignored, and a builtin SID given a formula ID.
func TestIDOfSID(t *testing.T) {
	pl := SourcePlan(identity.DefaultIDSource(), d789, nil)
	for _, c := range []struct {
		name   string
		b      []byte
		n, rid uint32
		miss   Miss
	}{
		{"RID 1107", binSID(t, d789+"-1107"), 1842601107, 1107, MissNone},
		{"trailing bytes", append(binSID(t, d789+"-1107"), 0), 0, 0, MissOtherDomain},
		{"builtin", binSID(t, "S-1-5-32-544"), 0, 0, MissOtherDomain},
		{"another domain", binSID(t, d74+"-1107"), 0, 1107, MissOtherDomain},
	} {
		n, rid, miss := pl.IDOfSID(c.b)
		if n != c.n || rid != c.rid || miss != c.miss {
			t.Errorf("IDOfSID(%s) = %d, RID %d, %v; want %d, RID %d, %v", c.name, n, rid, miss, c.n, c.rid, c.miss)
		}
	}
}
