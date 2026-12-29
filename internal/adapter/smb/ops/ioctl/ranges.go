package ioctl

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// zeroRange is MS-FSCC's FILE_ZERO_DATA_INFORMATION.
type zeroRange struct {
	FileOffset      uint64 `smb2:""`
	BeyondFinalZero uint64
}

// allocatedRange is MS-FSCC's FILE_ALLOCATED_RANGE_BUFFER: the range a query
// asks about, and each range of its answer.
type allocatedRange struct {
	FileOffset uint64 `smb2:""`
	Length     uint64
}

const (
	allocatedRangeLen = 16
	// maxRanges is the most ranges one query answers, 64 KiB of them.
	//
	// ponytail: a range costs two admitted Seek calls, so 8 MiB of answer would
	// ask a million. A client goes on from the last range, as after any cut
	// answer. Replace it with one service call that lists ranges if fragmented
	// files show it in a profile.
	maxRanges = 4096
)

// zeroData answers FSCTL_SET_ZERO_DATA (MS-FSA 2.1.5.10.39) by one Deallocate,
// which never moves the file's end.
func (h *Handlers) zeroData(ctx context.Context, r *core.Request, c Call) ([]byte, error) {
	var a zeroRange
	if _, err := a.DecodeWire(c.Input, r.Version); err != nil {
		return nil, fmt.Errorf("%w: %v", core.ErrDecode, err)
	}
	if a.BeyondFinalZero > math.MaxInt64 || a.FileOffset > a.BeyondFinalZero { // both are signed
		return nil, fmt.Errorf("%w: a zero from %#x to %#x", core.ErrDecode, a.FileOffset, a.BeyondFinalZero)
	}
	_, err := h.VFS.Deallocate(ctx, r.Call, c.Open.Ref, int64(a.FileOffset), int64(a.BeyondFinalZero-a.FileOffset)) //nolint:gosec // both fit, checked above
	return nil, err
}

// allocatedRanges answers FSCTL_QUERY_ALLOCATED_RANGES (MS-FSA 2.1.5.10.22): the
// file's data within the range asked, and ErrRangesCut beside the ranges that
// fit where there are more. A query of no byte, or from the file's end or past
// it, has none, whatever the client's room, once a Seek has judged the open.
//
// A query whose time runs out answers the ranges it found as cut, so the client
// goes on from them; with none found it fails as the Seek did.
func (h *Handlers) allocatedRanges(ctx context.Context, r *core.Request, c Call) ([]byte, error) {
	var a allocatedRange
	if _, err := a.DecodeWire(c.Input, r.Version); err != nil {
		return nil, fmt.Errorf("%w: %v", core.ErrDecode, err)
	}
	if a.FileOffset > math.MaxInt64 || a.Length > math.MaxInt64-a.FileOffset { // both are signed
		return nil, fmt.Errorf("%w: a query of %#x bytes from %#x", core.ErrDecode, a.Length, a.FileOffset)
	}
	var out resources.Buf
	ended := func(err error) ([]byte, error) {
		switch {
		case errors.Is(err, vfs.ErrPastEnd): // where a truncate between two calls leaves the end, too
			return out.B, nil
		case len(out.B) > 0 && (errors.Is(err, vfs.ErrDelay) || errors.Is(ctx.Err(), context.DeadlineExceeded)): // the service need not name the deadline in its error
			return out.B, ErrRangesCut
		}
		return nil, err
	}
	at, end := int64(a.FileOffset), int64(a.FileOffset+a.Length) //nolint:gosec // both fit, checked above
	for {
		// A limit of 0 is none, so a query of no byte asks after one.
		data, eof, err := h.VFS.Seek(ctx, r.Call, c.Open.Ref, at, vfs.SeekData, max(end-at, 1))
		switch {
		case err != nil:
			return ended(err)
		case a.Length == 0:
			return nil, nil
		case c.Room < allocatedRangeLen:
			return nil, TooSmall(allocatedRangeLen)
		case eof || data >= end:
			return out.B, nil
		case len(out.B) == min(int(c.Room/allocatedRangeLen), maxRanges)*allocatedRangeLen:
			return out.B, ErrRangesCut
		}
		if at, eof, err = h.VFS.Seek(ctx, r.Call, c.Open.Ref, data, vfs.SeekHole, end-data); err != nil {
			return ended(err)
		}
		if at > data { // else the data was zeroed since it was found
			x := allocatedRange{FileOffset: uint64(data), Length: uint64(at - data)} //nolint:gosec // neither is negative, and at is past data
			if err := x.EncodeWire(r.Version, &out); err != nil {
				return nil, err
			}
		}
		if eof || at >= end {
			return out.B, nil
		}
	}
}
