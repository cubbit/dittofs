package v4

import (
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// pynfsFragment is the fragment size pynfs's RPC layer writes: 4096 bytes of
// read size plus two (RFC 5531 section 11).
const pynfsFragment = 4098

// lastFragment is the record mark's last-fragment bit (RFC 5531 section 11).
const lastFragment = 1 << 31

// formerFragmentCap is the number of fragments a record once had to fit in,
// past which the reader closed the connection: a 1 MiB record split into
// pynfs's fragments needs more, so the record was refused before it could be
// answered.
const formerFragmentCap = 64

// A SETATTR whose attributes do not decode is answered NFS4ERR_BADXDR with
// the empty attrsset its result always carries, never a reply that stops
// short of it: SETATTR4res is a struct, status and attrsset, not a union
// whose failure arm is void (RFC 7530 sections 16.30 and 3.3.7). A reply
// without the bitmap leaves a client decoding past the record (RFC 21
// section 11.5).
func TestLoopbackAMalformedSetattrAnswersBadXDR(t *testing.T) {
	for _, c := range []struct {
		name string
		vals []byte
	}{
		{"no attribute data", nil},
		{"attribute data past its last attribute", []byte("Garbage data")},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := adaptertest.Budgets()
			adaptertest.CheckLeaks(t, b)
			n := serveLoop(t, b, memory.New(t), Table)
			cl := n.dial(t)
			made, err := n.mem.Create(t.Context(), n.mem.Admin(), n.mem.Store.Root, []byte("d"),
				vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o755)})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			compound := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: made.Handle}).
				raw(codeSetAttr, append(anonymous, fattrVals(c.vals, bitMode)...))
			rep, err := cl.Do(loopWithin(t), compound.call())
			if err != nil {
				t.Fatalf("SETATTR with %s made the server close the connection: %v", c.name, err)
			}
			if rep.Denied || rep.Stat != wire.AcceptSuccess {
				t.Fatalf("SETATTR with %s was answered denied %v, accept state %d; want a success", c.name, rep.Denied, rep.Stat)
			}
			body := rep.Body
			var head compoundHead
			off := compound.read(&head, body, 0)
			if head.Status != statusBadXDR || head.Count != 2 {
				t.Fatalf("SETATTR with %s answered status %d with %d results, want NFS4ERR_BADXDR %d with 2", c.name, head.Status, head.Count, statusBadXDR)
			}
			for _, want := range []struct {
				name       string
				op, status uint32
			}{
				{"PUTFH", codePutFH, statusOK},
				{"SETATTR", codeSetAttr, statusBadXDR},
			} {
				if off+8 > len(body) {
					t.Fatalf("the reply ended at byte %d of %d without the %s result", off, len(body), want.name)
				}
				op := binary.BigEndian.Uint32(body[off:])
				status := binary.BigEndian.Uint32(body[off+4:])
				off += 8
				if op != want.op || status != want.status {
					t.Fatalf("the %s result is operation %d status %d, want %d status %d", want.name, op, status, want.op, want.status)
				}
			}
			if off+4 > len(body) {
				t.Fatalf("the SETATTR result ended at byte %d of %d without its attrsset", off, len(body))
			}
			if words := binary.BigEndian.Uint32(body[off:]); words != 0 {
				t.Errorf("SETATTR's attrsset names %d words, want none", words)
			}
			off += 4
			if off != len(body) {
				t.Errorf("%d bytes follow SETATTR's attrsset", len(body)-off)
			}
		})
	}
}

// A 1 MiB WRITE is answered when its record arrives in fragments smaller than
// the cap: pynfs splits at 4098 bytes, so the record comes in more than 64
// fragments, and the reader must still join it and answer the WRITE (RFC 21
// section 2.3, RFC 5531 section 11).
func TestLoopbackALargeWriteInSmallFragmentsIsAnswered(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	cl := n.dial(t)
	made, err := n.mem.Create(t.Context(), n.mem.Admin(), n.mem.Store.Root, []byte("f"),
		vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	data := pattern(maxIO)
	compound := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: made.Handle}).
		op(codeWrite, &writeArgs{Offset: 0, Stable: stableHow{How: unstable}, Data: data})
	rec := nfsclient.Encode(1, compound.call())
	frags := (len(rec) + pynfsFragment - 1) / pynfsFragment
	if frags <= formerFragmentCap {
		t.Fatalf("the WRITE record is %d fragments at %d bytes, want more than the %d it once had to fit in", frags, pynfsFragment, formerFragmentCap)
	}
	var framed []byte
	for off := 0; off < len(rec); off += pynfsFragment {
		end := min(off+pynfsFragment, len(rec))
		last := uint32(0)
		if end == len(rec) {
			last = lastFragment
		}
		framed = binary.BigEndian.AppendUint32(framed, last|uint32(end-off))
		framed = append(framed, rec[off:end]...)
	}
	if err := cl.Write(framed); err != nil {
		t.Fatalf("writing a %d-byte record in %d fragments: %v", len(rec), frags, err)
	}
	got, err := cl.Read(loopWithin(t))
	if err != nil {
		t.Fatalf("a WRITE record of %d bytes in %d fragments got no reply: %v", len(rec), frags, err)
	}
	rep, err := nfsclient.Decode(got)
	if err != nil {
		t.Fatalf("decoding the reply: %v", err)
	}
	r := compound.decode(rep)
	if r.status != statusOK || len(r.results) != 2 {
		t.Fatalf("the WRITE answered status %d with %d results, want NFS4_OK with 2", r.status, len(r.results))
	}
	if got := r.results[1].write.Count; got != maxIO {
		t.Errorf("WRITE answered count %d, want %d", got, maxIO)
	}
}
