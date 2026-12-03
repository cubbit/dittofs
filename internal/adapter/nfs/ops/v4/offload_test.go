package v4

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
)

// OFFLOAD_CANCEL's and OFFLOAD_STATUS's operation codes, written from RFC 7862
// section 15 rather than taken from the package.
const (
	codeOffloadCancel = 66
	codeOffloadStatus = 67
)

// OFFLOAD_STATUS and OFFLOAD_CANCEL of any stateid on a current filehandle,
// the special stateids and one never issued among them, are NFS4ERR_BAD_STATEID with no mutating call:
// every COPY is answered synchronously and no copy stateid is issued, so an
// offload operation names nothing (RFC 21 section 9.4). An offload operation
// that reached a mutating call, or answered a stateid as a copy, fails here.
func TestTheOffloadOperationsAreBadStateid(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	for _, code := range []uint32{codeOffloadStatus, codeOffloadCancel} {
		for _, s := range []struct {
			name string
			id   []byte
		}{
			{"the anonymous stateid", anonymous},
			{"the all-ones stateid", bypass},
			{"the current stateid", stateid(1, 0)},
			{"one never issued", stateid(1, 0x5a)},
		} {
			got := member(t, rn, rn.Mem.Admin(), 2, rn.Mem.Store.Root, code, s.id, adaptertest.Expect{})
			if want := opHead(code, statusBadStateid); !bytes.Equal(got, want) {
				t.Errorf("operation %d of %s answered %x, want %x", code, s.name, got, want)
			}
		}
	}
}

// OFFLOAD_STATUS and OFFLOAD_CANCEL decode a whole stateid4: half of one is
// NFS4ERR_BADXDR, which RFC 7862 section 11.2 lists for both, never the
// NFS4ERR_BAD_STATEID a decode taking whatever bytes are left would reach. An
// offload reply ends the COMPOUND, so only a short stateid shows the decode.
func TestTheOffloadOperationsDecodeAWholeStateid(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	id := stateid(1, 0x5a)
	half := id[:len(id)/2]
	for _, code := range []uint32{codeOffloadStatus, codeOffloadCancel} {
		got := member(t, rn, rn.Mem.Admin(), 2, rn.Mem.Store.Root, code, half, adaptertest.Expect{})
		if want := opHead(code, statusBadXDR); !bytes.Equal(got, want) {
			t.Errorf("operation %d of half a stateid answered %x, want %x", code, got, want)
		}
	}
}

// knfsd's captured ALLOCATE, its arguments followed by the GETATTR the
// compound holds after it, is NFS4ERR_NOTSUPP with no mutating call, never
// knfsd's success: nothing below this adapter reserves space (RFC 21 section
// 9.3).
func TestKnfsdsAllocateIsNotSupp(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	// ALLOCATE's code is at 152 of the call, after SEQUENCE and PUTFH; its
	// arguments, and the GETATTR after them, run to the end.
	const at = 152
	call := golden(t, "knfsd-nfs4-nfs42-allocate-call")
	if !bytes.Equal(call[at:at+4], words(codeAllocate)) {
		t.Fatalf("the capture holds %x at %d, want ALLOCATE's code %d", call[at:at+4], at, codeAllocate)
	}
	got := member(t, rn, rn.Mem.Admin(), 2, nil, codeAllocate, call[at+4:], adaptertest.Expect{})
	if want := opHead(codeAllocate, statusNotSupp); !bytes.Equal(got, want) {
		t.Errorf("knfsd's ALLOCATE answered %x, want %x", got, want)
	}
}
