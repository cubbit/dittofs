package ops

import (
	"context"
	"errors"
	"fmt"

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

const (
	eaHead     = 8     // the bytes of a FullEa before its name
	eaAlign    = 4     // each entry but the first starts at a multiple of it
	maxEAValue = 65535 // the most an entry's 16-bit EaValueLength counts
)

// fullEAs is the entries that list xs, in their order.
//
// ponytail: a value of 65536 bytes, which NFS may set, is one more than an
// entry counts, so it is left out here, and a query that names it is refused.
// Nothing shorter than another format lifts it.
func fullEAs(xs []vfs.Xattr) []wire.FullEa {
	eas := make([]wire.FullEa, 0, len(xs))
	for _, x := range xs {
		if len(x.Value) <= maxEAValue {
			eas = append(eas, wire.FullEa{Name: x.Name, Value: x.Value})
		}
	}
	return eas
}

// fitEAs is how many of eas fit in room bytes, each whole, and how many bytes
// those take.
func fitEAs(eas []wire.FullEa, room int) (count, length int) {
	for _, ea := range eas {
		start := (length + eaAlign - 1) &^ (eaAlign - 1)
		end := start + eaHead + len(ea.Name) + 1 + len(ea.Value)
		if end > room {
			break
		}
		count, length = count+1, end
	}
	return count, length
}

// fullEa answers the file's extended attributes: those the input names, or all
// of them from where the scan on this open is, which the answer moves on.
func (q query) fullEa(ctx context.Context) (information, error) {
	xs, err := q.vfs.Xattrs(ctx, q.call, q.open.Ref.Handle)
	if err != nil {
		return nil, err
	}
	if len(q.req.Input) > 0 {
		return q.namedEAs(xs)
	}
	eas := fullEAs(xs)
	if len(eas) == 0 {
		return nil, errNoEAs
	}
	next, err := q.scanStart(len(eas))
	if err != nil {
		return nil, err
	}
	eas = eas[next:]
	if q.req.Flags&returnSingleEntry != 0 {
		eas = eas[:1]
	}
	n, _ := fitEAs(eas, int(q.req.OutputBufferLength))
	if n == 0 {
		return nil, errEARoom
	}
	q.s.Files.Change(q.s.Tree.ID, q.open.ID, func(o *protocol.Open) { o.NextEA = next + n })
	return cutEAs(eas, n)
}

// scanStart is the first entry of count to answer: the one the request's index
// names, counted from 1, or the one after the last this open was answered.
//
// decision: an index one past the last attribute is answered as the end of a
// scan, as Microsoft's published FAT driver answers a caller that counts through
// them, where MS-SMB2 3.3.5.20.1 has every index out of range be
// STATUS_NONEXISTENT_EA_ENTRY. Overturned if a client is found that takes the
// end for an attribute it asked for.
//
// ponytail: the place is a count, so an attribute set or removed between two
// queries of one scan shifts it by one. Keep the last name answered instead if
// a client is found that changes them while it lists them.
func (q query) scanStart(count int) (int, error) {
	if q.req.Flags&indexSpecified != 0 {
		past := uint64(count) + 1 //nolint:gosec // a slice's length
		switch i := uint64(q.req.AdditionalInformation); {
		case i == 0 || i > past:
			return 0, errNoSuchEA
		case i == past:
			return 0, errNoMoreEAs
		default:
			return int(i) - 1, nil //nolint:gosec // less than count
		}
	}
	if q.req.Flags&restartScan != 0 {
		return 0, nil
	}
	if q.open.NextEA >= count {
		return 0, errNoMoreEAs
	}
	return q.open.NextEA, nil
}

// cutEAs answers the first n of eas, errInfoCut where that leaves one out.
func cutEAs(eas []wire.FullEa, n int) (information, error) {
	var err error
	if n < len(eas) {
		err = errInfoCut
	}
	return &wire.FileFullEaInformation{EAs: eas[:n]}, err
}

// namedEAs answers the attributes the input names, in its order and spelling,
// and a name asked twice once.
//
// decision: an attribute the file does not have is answered with an empty value,
// as Microsoft's published FAT driver answers it, where MS-FSCC says nothing.
// Overturned if a client is found that takes the empty value for one it has.
func (q query) namedEAs(xs []vfs.Xattr) (information, error) {
	var ask wire.FileGetEaInformation
	if _, err := ask.DecodeWire(q.req.Input, q.v); err != nil {
		return nil, fmt.Errorf("%w: the names of extended attributes: %v", core.ErrDecode, err)
	}
	have := make(map[string][]byte, len(xs))
	for _, x := range xs { // in byte order, so the first of two that match is kept
		name := string(vfs.FoldUpcase.Fold(x.Name))
		if _, ok := have[name]; !ok {
			have[name] = x.Value
		}
	}
	eas := make([]wire.FullEa, 0, len(ask.Names))
	asked := make(map[string]bool, len(ask.Names))
	for _, a := range ask.Names {
		name := string(vfs.FoldUpcase.Fold(a.Name))
		if asked[name] {
			continue
		}
		asked[name] = true
		value := have[name]
		if len(value) > maxEAValue {
			return nil, &vfs.InvalidError{Cause: vfs.TooBig}
		}
		eas = append(eas, wire.FullEa{Name: a.Name, Value: value})
	}
	if q.req.Flags&returnSingleEntry != 0 {
		eas = eas[:min(1, len(eas))]
	}
	n, _ := fitEAs(eas, int(q.req.OutputBufferLength))
	if n == 0 {
		return nil, errEARoom
	}
	return cutEAs(eas, n)
}
