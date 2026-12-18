package enginetest

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// A fault set on one file's offers reaches that file's reads alone: flipped,
// its first byte comes back inverted, failed, every read fails, and the other
// file's reads return its bytes unchanged.
func TestOfferFaultsReachOnlyTheirFile(t *testing.T) {
	for _, c := range []struct {
		name  string
		set   func(o *OfferFaults, id journal.FileID)
		want  string // what a read of the faulted file returns
		fails bool   // the read fails instead
	}{
		{"flip", (*OfferFaults).FlipOffered, "\x9eaaa", false},
		{"fail", (*OfferFaults).FailOffered, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, h := fake(t, 0)
			a, b := journal.NewFileID([16]byte{'a'}), journal.NewFileID([16]byte{'b'})
			write(t, h, a, 0, "aaaa")
			write(t, h, b, 0, "bbbb")
			o := NewOfferFaults(h)
			c.set(o, a)
			all := journal.Version{Counter: 1 << 40}
			seen := 0
			err := o.OffloadMany(t.Context(), []journal.Capture{{ID: a, Through: all}, {ID: b, Through: all}}, 1<<20, 0, func(_ context.Context, offers []journal.Offer, _ func(journal.FileID, []journal.Extent) error) error {
				seen = len(offers)
				for _, of := range offers {
					p := make([]byte, 4)
					_, err := of.Offered.ReadAt(p, 0)
					switch {
					case of.ID == b && (err != nil || string(p) != "bbbb"):
						t.Errorf("the other file's read = %q, %v; want its bytes unchanged", p, err)
					case of.ID == a && c.fails && !errors.Is(err, ErrOfferedRead):
						t.Errorf("the failed file's read = %v, want ErrOfferedRead", err)
					case of.ID == a && !c.fails && (err != nil || string(p) != c.want):
						t.Errorf("the flipped file's read = %q, %v; want %q", p, err, c.want)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if seen != 2 {
				t.Errorf("%d offers, want one per file", seen)
			}
		})
	}
}
