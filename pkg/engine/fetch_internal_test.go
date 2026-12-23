package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// A carved part is refused before any fetch when its span cannot be read
// from its chunk: lost with no location; corrupt when its location names no
// block or no bytes, has a negative field, overflows or passes its block, or
// when its ref does not cover the part exactly or skips a negative count. A
// part a store answered right passes.
func TestPartErr(t *testing.T) {
	const blockSize, n = 1 << 20, 4096
	good := part{off: n, end: 2 * n, res: resCarved, sp: entity.Span{
		Ref: entity.ChunkRef{Chunk: entity.ChunkHash{1}, Offset: n, Length: n, Skip: n},
		Loc: entity.Location{Block: entity.BlockName{1}, Position: 0, Length: 2 * n, BlockSize: blockSize},
	}}
	for _, c := range []struct {
		name string
		edit func(*part)
		want error
	}{
		{"right", func(*part) {}, nil},
		{"no location", func(p *part) { p.sp.Loc = entity.Location{} }, vfserr.ErrLost},
		{"negative position", func(p *part) { p.sp.Loc.Position = -1 }, vfserr.ErrCorrupt},
		{"negative length", func(p *part) { p.sp.Loc.Length = -1 }, vfserr.ErrCorrupt},
		{"negative block size", func(p *part) { p.sp.Loc.BlockSize = -1 }, vfserr.ErrCorrupt},
		{"no block", func(p *part) { p.sp.Loc.Block = entity.BlockName{} }, vfserr.ErrCorrupt},
		{"no bytes", func(p *part) { p.sp.Loc.Length = 0 }, vfserr.ErrCorrupt},
		{"position and length overflow", func(p *part) { p.sp.Loc.Position, p.sp.Loc.Length = math.MaxInt64-1, 2 }, vfserr.ErrCorrupt},
		{"past the block", func(p *part) { p.sp.Loc.Position = blockSize - 1 }, vfserr.ErrCorrupt},
		{"a ref starting after the part", func(p *part) { p.sp.Ref.Offset++ }, vfserr.ErrCorrupt},
		{"a ref shorter than the part", func(p *part) { p.sp.Ref.Length-- }, vfserr.ErrCorrupt},
		{"a negative skip", func(p *part) { p.sp.Ref.Skip = -1 }, vfserr.ErrCorrupt},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := good
			c.edit(&p)
			err := partErr(p)
			if (c.want == nil) != (err == nil) || !errors.Is(err, c.want) {
				t.Errorf("partErr = %v, want %v", err, c.want)
			}
		})
	}
}

// A fetch's end maps in a fixed order, since several of these errors wrap
// others: the read's own cancel as itself; an absent block lost, before
// corruption; corruption, a malformed range included, corrupt, before a
// destroyed material and any transient it also wraps; a destroyed material
// lost; a material unavailable or unknown, and throttling, unavailable and
// never fetched again, before the transient they wrap; any other transient
// end fetched again; and everything else, the deadline among it, unavailable.
func TestFetchErr(t *testing.T) {
	both := func(a, b error) error { return fmt.Errorf("%w and %w", a, b) }
	for _, c := range []struct {
		name   string
		err    error
		ctxErr error
		want   error
		again  bool
	}{
		{"cancelled", context.Canceled, context.Canceled, context.Canceled, false},
		{"cancelled mid-transient", remote.ErrTransient, context.Canceled, context.Canceled, false},
		{"not found", remote.ErrNotFound, nil, vfserr.ErrLost, false},
		{"corrupt", remote.ErrCorrupt, nil, vfserr.ErrCorrupt, false},
		{"malformed", remote.ErrMalformed, nil, vfserr.ErrCorrupt, false},
		{"corrupt and transient", both(remote.ErrTransient, remote.ErrCorrupt), nil, vfserr.ErrCorrupt, false},
		{"material destroyed", keys.ErrMaterialDestroyed, nil, vfserr.ErrLost, false},
		{"destroyed and transient", both(remote.ErrTransient, keys.ErrMaterialDestroyed), nil, vfserr.ErrLost, false},
		{"not found and corrupt", both(remote.ErrCorrupt, remote.ErrNotFound), nil, vfserr.ErrLost, false},
		{"destroyed and corrupt", both(keys.ErrMaterialDestroyed, remote.ErrCorrupt), nil, vfserr.ErrCorrupt, false},
		{"unavailable and transient", both(remote.ErrTransient, keys.ErrMaterialUnavailable), nil, vfserr.ErrUnavailable, false},
		{"material unavailable", keys.ErrMaterialUnavailable, nil, vfserr.ErrUnavailable, false},
		{"material unknown", keys.ErrUnknownMaterial, nil, vfserr.ErrUnavailable, false},
		{"throttled", remote.ErrThrottled, nil, vfserr.ErrUnavailable, false},
		{"transient", remote.ErrTransient, nil, vfserr.ErrUnavailable, true},
		{"invalid", remote.ErrInvalid, nil, vfserr.ErrUnavailable, false},
		{"denied", remote.ErrDenied, nil, vfserr.ErrUnavailable, false},
		{"deadline", context.DeadlineExceeded, context.DeadlineExceeded, vfserr.ErrUnavailable, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, again := fetchErr(c.err, c.ctxErr)
			if !errors.Is(got, c.want) || again != c.again {
				t.Errorf("fetchErr(%v) = %v, again %v; want %v, again %v", c.err, got, again, c.want, c.again)
			}
			for _, other := range []error{vfserr.ErrLost, vfserr.ErrCorrupt, vfserr.ErrUnavailable} {
				if other != c.want && errors.Is(got, other) {
					t.Errorf("fetchErr(%v) = %v, which also matches %v", c.err, got, other)
				}
			}
		})
	}
}

// A block's encodings reach the codec as one census entry per material each
// encoding used, or one with no material for an encoding that used none, in
// the encodings' order.
func TestCensusOf(t *testing.T) {
	m1 := entity.MaterialRef{Kind: "data-key", ID: "k1", Fingerprint: [32]byte{0: 1}}
	m2 := entity.MaterialRef{Kind: "data-key", ID: "k2", Fingerprint: [32]byte{0: 2}}
	for _, tc := range []struct {
		name string
		in   []entity.Encoding
		want remote.Census
	}{
		{"none", nil, nil},
		{"an encoding with no material", []entity.Encoding{{Transform: 1, Version: 2}}, remote.Census{{Transform: 1, Version: 2}}},
		{"an encoding with one material", []entity.Encoding{{Transform: 3, Version: 1, Applied: true, Material: []entity.MaterialRef{m1}}},
			remote.Census{{Transform: 3, Version: 1, Kind: m1.Kind, ID: m1.ID, Fingerprint: m1.Fingerprint}}},
		{"an encoding with two materials", []entity.Encoding{{Transform: 3, Version: 1, Material: []entity.MaterialRef{m1, m2}}},
			remote.Census{{Transform: 3, Version: 1, Kind: m1.Kind, ID: m1.ID, Fingerprint: m1.Fingerprint}, {Transform: 3, Version: 1, Kind: m2.Kind, ID: m2.ID, Fingerprint: m2.Fingerprint}}},
		{"two encodings", []entity.Encoding{{Transform: 1, Version: 1}, {Transform: 3, Version: 2, Material: []entity.MaterialRef{m2}}},
			remote.Census{{Transform: 1, Version: 1}, {Transform: 3, Version: 2, Kind: m2.Kind, ID: m2.ID, Fingerprint: m2.Fingerprint}}},
	} {
		if got := censusOf(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("%s: censusOf(%+v) = %+v, want %+v", tc.name, tc.in, got, tc.want)
		}
	}
}
