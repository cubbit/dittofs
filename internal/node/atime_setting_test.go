package node_test

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// RFC 7 section 9.2: a share's atime setting says whether an NFSv3 READ after
// a write moves the file's access time: relative, which a share with no row
// runs, moves it past the write, and off leaves it. A row written while the
// node serves holds from the next READ, in its own share alone.
func TestTheAtimeSettingReachesAServedShare(t *testing.T) {
	n := newDurNode(t, nil)
	other := &durNode{h: n.h, sh: openShare(t, n.h, "other")}
	other.root = entity.NewHandle(other.sh.ID, other.sh.Root)
	caughtUp(t, n.h)
	c := n.v3(t)
	f, g := n.file(t, "f").Handle, other.file(t, "g").Handle

	set := func(policy string) {
		t.Helper()
		putRowGen(t, n.h, entity.SettingScope{Kind: entity.ScopeShare, ID: n.sh.ID}, "atime", []byte(policy))
		caughtUp(t, n.h)
	}
	// moves writes fh, reads it back and reports whether the read moved its
	// access time.
	moves := func(fh entity.Handle) bool {
		t.Helper()
		data := []byte("read back")
		mustWrite(t, c, fh, 0, data, fileSync, "the WRITE")
		attr := func() time.Time {
			r, err := n.h.Node().Service().GetAttr(t.Context(), rootCall(), fh)
			if err != nil {
				t.Fatalf("GetAttr: %v", err)
			}
			return r.Access
		}
		before := attr()
		n.h.Clock().Advance(time.Second)
		n.readBack(t, fh, data, "the READ")
		return attr().After(before)
	}

	if !moves(f) {
		t.Error("with no atime row, a READ after a WRITE left the access time, want it moved")
	}
	set(`"off"`)
	if moves(f) {
		t.Error("with atime off, a READ after a WRITE moved the access time, want it left")
	}
	if !moves(g) {
		t.Error("with another share's atime off, a READ after a WRITE left the access time, want it moved")
	}
	set(`"relative"`)
	if !moves(f) {
		t.Error("with atime relative again, a READ after a WRITE left the access time, want it moved")
	}
}
