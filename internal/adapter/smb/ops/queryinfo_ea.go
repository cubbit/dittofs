package ops

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The Flags of a QUERY_INFO for extended attributes (MS-SMB2 2.2.37).
const (
	restartScan       = 0x00000001
	returnSingleEntry = 0x00000002
	indexSpecified    = 0x00000004
)

// The refusals of a query for extended attributes (MS-FSA 2.1.5.12.12).
var (
	errNoEAs     = errors.New("smb: the file has no extended attributes")
	errNoMoreEAs = errors.New("smb: every extended attribute was returned")
	errNoSuchEA  = errors.New("smb: no extended attribute has that index")
	errEARoom    = errors.New("smb: a buffer that takes no extended attribute whole")
)

// errEAsChange is a query's answer where the attributes changed each time
// between their listing and their reading: the client asks again.
//
// decision: it names DelayResources, though no pool of the node is spent, for the
// status that cause has: a client answered STATUS_INSUFFICIENT_RESOURCES may ask
// again, where one of the file's own statuses would tell of a file that is not
// so. Overturned once a Delay has a cause for a file that changes under a read.
var errEAsChange = fmt.Errorf("%w: the file's extended attributes keep changing", &vfs.Delay{Cause: vfs.DelayResources})

const (
	eaHead     = 8           // the bytes of a FullEa before its name
	eaAlign    = 4           // each entry but the first starts at a multiple of it
	maxEAValue = 65535       // the most an entry's 16-bit EaValueLength counts
	everyEA    = math.MaxInt // the room, and the number, that lists all a file has
	eaRounds   = 3           // how often a query lists again what changed before it was read
)

// eaPage is the attributes after the one named after, nil for the first, that
// an answer of room bytes and most attributes lists: as many of xs as fit whole,
// how many those are and how many bytes they take. xs goes past them where the
// file holds more that such an answer had no room for.
//
// ponytail: the names listed are held and not charged, as many as a file may have
// at most (RFC 7 §2.7). Charge them once a profile shows many such queries at
// once.
//
// ponytail: a value of 65536 bytes, which NFS may set, is one more than an
// entry counts, so it is left out here, and a query that names it is refused.
// Nothing shorter than another format lifts it.
func (q query) eaPage(ctx context.Context, after []byte, room, most int) (xs []vfs.XattrSize, fit, length int, err error) {
	list := room
	if most == 1 {
		list = 0 // a page of the one that passes it
	}
	for ; ; list = max(list, maxTransfer) { // again only past a value left out, and those are long
		page, more, err := q.vfs.XattrSizes(ctx, q.call, q.open.Ref.Handle, after, list)
		if err != nil {
			return nil, 0, 0, err
		}
		for _, x := range page {
			if x.Size <= maxEAValue && len(xs) < most {
				xs = append(xs, x)
			}
		}
		if fit, length = fitEAs(xs, room); fit < len(xs) || fit == most || !more {
			return xs, fit, length, nil
		}
		after = page[len(page)-1].Name
	}
}

// fitEAs is how many of xs fit in room bytes as entries, each whole, and how
// many bytes those take.
func fitEAs(xs []vfs.XattrSize, room int) (count, length int) {
	for _, x := range xs {
		start := (length + eaAlign - 1) &^ (eaAlign - 1)
		end := start + eaHead + len(x.Name) + 1 + x.Size
		if end > room {
			break
		}
		count, length = count+1, end
	}
	return count, length
}

// fullEa answers the file's extended attributes: those the input names, or all
// of them from where the scan on this open is, which the answer moves on. Where
// one is removed, or grows, between its listing and its reading, both are made
// again, eaRounds times at most.
func (q query) fullEa(ctx context.Context) (information, error) {
	if len(q.req.Input) > 0 {
		return q.namedEAs(ctx)
	}
	after, err := q.scanStart(ctx)
	if err != nil {
		return nil, err
	}
	most := everyEA
	if q.req.Flags&returnSingleEntry != 0 {
		most = 1
	}
	for range eaRounds {
		xs, fit, length, err := q.eaPage(ctx, after, int(q.req.OutputBufferLength), most)
		switch {
		case err != nil:
			return nil, err
		case len(xs) == 0:
			return nil, q.eaEnd(ctx)
		case fit == 0:
			return nil, errEARoom
		}
		if err := q.charge(ctx, length); err != nil {
			return nil, err
		}
		read, err := q.vfs.XattrValues(ctx, q.call, q.open.Ref.Handle, xs[:fit])
		if err != nil {
			return nil, err
		}
		if len(read) < fit {
			continue
		}
		eas := make([]wire.FullEa, fit)
		for i, x := range read {
			eas[i] = wire.FullEa{Name: x.Name, Value: x.Value}
		}
		q.s.Files.Change(q.s.Tree.ID, q.open.ID, func(o *protocol.Open) { o.LastEA = xs[fit-1].Name })
		return listedEAs(eas, fit < len(xs))
	}
	return nil, errEAsChange
}

// eaEnd is the answer of a scan with no attribute left: that every one was
// returned, or that the file has none, as where all were removed since.
func (q query) eaEnd(ctx context.Context) error {
	xs, _, _, err := q.eaPage(ctx, nil, everyEA, 1)
	if err != nil {
		return err
	}
	if len(xs) == 0 {
		return errNoEAs
	}
	return errNoMoreEAs
}

// scanStart is the name after which the scan goes on, nil for the first: that
// before the attribute the request's index names, counted from 1, or that of the
// last this open was answered.
//
// decision: an index one past the last attribute is answered as the end of a
// scan, as Microsoft's published FAT driver answers a caller that counts through
// them, where MS-SMB2 3.3.5.20.1 has every index out of range be
// STATUS_NONEXISTENT_EA_ENTRY. Overturned if a client is found that takes the
// end for an attribute it asked for.
func (q query) scanStart(ctx context.Context) ([]byte, error) {
	if q.req.Flags&indexSpecified == 0 {
		if q.req.Flags&restartScan != 0 {
			return nil, nil
		}
		return q.open.LastEA, nil
	}
	xs, _, _, err := q.eaPage(ctx, nil, everyEA, everyEA)
	if err != nil {
		return nil, err
	}
	past := uint64(len(xs)) + 1 //nolint:gosec // a slice's length
	switch i := uint64(q.req.AdditionalInformation); {
	case len(xs) == 0:
		return nil, errNoEAs
	case i == 0 || i > past:
		return nil, errNoSuchEA
	case i == 1:
		return nil, nil
	default: // past itself ends the scan, as nothing sorts after the last
		return xs[i-2].Name, nil
	}
}

// listedEAs answers eas, with errInfoCut where some were left out.
func listedEAs(eas []wire.FullEa, cut bool) (information, error) {
	var err error
	if cut {
		err = errInfoCut
	}
	return &wire.FileFullEaInformation{EAs: eas}, err
}

// namedEAs answers the attributes the input names, in its order and spelling,
// and a name asked twice once.
//
// decision: an attribute the file does not have is answered with an empty value,
// as Microsoft's published FAT driver answers it, where MS-FSCC says nothing.
// Overturned if a client is found that takes the empty value for one it has.
func (q query) namedEAs(ctx context.Context) (information, error) {
	var ask wire.FileGetEaInformation
	if _, err := ask.DecodeWire(q.req.Input, q.v); err != nil {
		return nil, fmt.Errorf("%w: the names of extended attributes: %v", core.ErrDecode, err)
	}
	for range eaRounds {
		stored, _, err := q.vfs.XattrSizes(ctx, q.call, q.open.Ref.Handle, nil, everyEA)
		if err != nil {
			return nil, err
		}
		have := make(map[string]vfs.XattrSize, len(stored))
		for _, x := range stored { // in byte order, so the first of two that match is kept
			name := string(vfs.FoldUpcase.Fold(x.Name))
			if _, ok := have[name]; !ok {
				have[name] = x
			}
		}
		var named, held []vfs.XattrSize // each as the client spelled it, and as the file does
		asked := make(map[string]bool, len(ask.Names))
		for _, a := range ask.Names {
			name := string(vfs.FoldUpcase.Fold(a.Name))
			if asked[name] {
				continue
			}
			asked[name] = true
			x := have[name] // no name where the file has none
			if x.Size > maxEAValue {
				return nil, &vfs.InvalidError{Cause: vfs.TooBig}
			}
			named, held = append(named, vfs.XattrSize{Name: a.Name, Size: x.Size}), append(held, x)
		}
		if q.req.Flags&returnSingleEntry != 0 {
			named = named[:min(1, len(named))]
		}
		fit, length := fitEAs(named, int(q.req.OutputBufferLength))
		if fit == 0 {
			return nil, errEARoom
		}
		if err := q.charge(ctx, length); err != nil {
			return nil, err
		}
		want := slices.DeleteFunc(slices.Clone(held[:fit]), func(x vfs.XattrSize) bool { return x.Name == nil })
		read, err := q.vfs.XattrValues(ctx, q.call, q.open.Ref.Handle, want)
		if err != nil {
			return nil, err
		}
		if len(read) < len(want) {
			continue
		}
		eas := make([]wire.FullEa, fit)
		for i, x := range named[:fit] {
			eas[i].Name = x.Name
			if held[i].Name != nil {
				eas[i].Value, read = read[0].Value, read[1:]
			}
		}
		return listedEAs(eas, fit < len(named))
	}
	return nil, errEAsChange
}
