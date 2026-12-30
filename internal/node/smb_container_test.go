package node_test

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// What the container's row sends and reads beyond the other SMB rows' numbers.
const (
	smbReadCommand = 0x0008
	smbEndOfFile   = 0xC0000011
	smbFileEnd     = 20 // FileEndOfFileInformation (MS-FSCC 2.4.14)

	containerPiece = 64 << 10 // what the client overwrites at a time
	containerRun   = 4        // the pieces of one WRITE that fills it, or one READ
	containerDepth = 16       // the requests on their way at once
	containerLost  = 10 * time.Second
)

// "§2 profile containers", its I/O without Windows, and the volume of "§6.4, §9.4 stable on
// persistent": a client fills a container of 1 GiB through one persistent handle with a
// lease, and overwrites 64 KiB pieces of it at random, none of them written through. The node
// is lost at a random one, and later the connection alone, for 10 s. The handle is taken back
// each time, and every WRITE that was answered is there, the later of two to one piece. Then
// the handle cuts the container by a fifth, and after a restart it is the prefix it should be.
// Catches an answered WRITE lost, or an older one read back, a second open, a truncate that
// loses bytes before the new end, and one that leaves them past it.
//
// Under the race detector, -short and coverage it is 64 MiB.
func TestAProfileContainerKeepsEveryAnsweredWrite(t *testing.T) {
	pieces := 1 << 30 / containerPiece
	if testing.Short() || raceEnabled || testing.CoverMode() != "" {
		pieces = 64 << 20 / containerPiece
	}
	prof.Watch(t, prof.Options{HeapSlack: 256 << 20})
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	n := buildAvailable(t, nil)
	c := &container{n: n, f: n.file(t, "profile.vhdx"), rnd: rand.New(rand.NewPCG(seed, 0)), last: make([]uint64, pieces), adrift: map[int]uint64{}}
	c.opens(t, 0, smbKept(1, true))
	open := n.recorded(t, c.f).ID
	c.fills(t)

	batches := pieces * 5 / 8 / containerDepth // 10,240 WRITEs of the 16,384 pieces
	crash := c.rnd.IntN(batches)
	for i := range batches {
		sent := c.overwrites(t)
		if i == crash {
			c.loses(t, sent)
			n.crash(t)
			c.opens(t, c.o.ID, smbTaken(c.o, 1, true))
			c.has(t, "the crash", pieces)
			continue
		}
		c.settles(t, sent)
	}
	c.loses(t, c.overwrites(t))
	n.h.Clock().Advance(containerLost)
	c.opens(t, c.o.ID, smbTaken(c.o, 1, true))
	c.settles(t, c.overwrites(t))
	c.has(t, "the connection was lost", pieces)
	if got := n.recorded(t, c.f).ID; got != open {
		t.Errorf("the container is open as %d once taken back twice, want %d as from the start", got, open)
	}

	end := uint64(pieces) * containerPiece * 4 / 5 &^ 511 // within a piece
	c.cuts(t, end)
	n.h.Restart(t)
	if err := n.h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start after the restart: %v", err)
	}
	caughtUp(t, n.h)
	c.opens(t, c.o.ID, smbTaken(c.o, 1, true))
	whole := int(end / containerPiece)
	c.has(t, "the truncate and a restart", whole)
	c.o.reads(t, end, 1).atOnce(t, "a READ at the new end", smbEndOfFile)
	c.cuts(t, end+containerPiece)
	tail := c.o.reads(t, uint64(whole)*containerPiece, 2*containerPiece).answered(t)
	want := append(containerBytes(c.last[whole])[:end%containerPiece], make([]byte, containerPiece)...)
	if tail.err != nil || tail.status != smbOK || !bytes.Equal(smbDataRead(tail.body), want) {
		t.Errorf("a READ of the last piece, extended again, was answered %v and %d bytes; want what was before the end, then zeros", tail, len(smbDataRead(tail.body)))
	}
}

// container is a file a client writes through one persistent handle. Each WRITE of a piece
// holds a number, one more than the WRITE's before it.
type container struct {
	n      *smbNode
	f      vfs.CreateResult
	o      *smbOpen // the handle
	rnd    *rand.Rand
	number uint64         // the last WRITE's
	last   []uint64       // by piece, the number of the last WRITE answered a success
	adrift map[int]uint64 // by piece, the number of a later one whose reply was lost with its connection
}

// containerWrite is a WRITE of one piece, on its way.
type containerWrite struct {
	*smbSent
	piece  int
	number uint64
}

// containerBytes is what the WRITE of number writes to its piece.
func containerBytes(number uint64) []byte {
	b := make([]byte, containerPiece)
	for i := 0; i < len(b); i += 8 {
		binary.LittleEndian.PutUint64(b[i:], number<<16|uint64(i/8))
	}
	return b
}

// opens opens the container with a lease on it, or takes its handle back, as kept asks, on a
// new connection whose session ends previous.
func (c *container) opens(t *testing.T, previous uint64, kept smbContext) {
	t.Helper()
	const name = "profile.vhdx"
	o := c.n.machine(t, 1, containerDepth*containerRun).after(t, previous).on(t, c.n.sh)
	created := o.does(t, smbCreate, smbAsking(smbSharing(name, 0), smbLeaseLevel, kept, smbLease(name))).Body
	if got := smbLeased(t, name, created); got != smbReadWriteHandle {
		t.Fatalf("the container's handle has the lease states %#x, want %#x", got, smbReadWriteHandle)
	}
	c.o = o.named(created)
}

// fills writes every piece once.
func (c *container) fills(t *testing.T) {
	t.Helper()
	for at := 0; at < len(c.last); {
		var sent []*smbSent
		for ; at < len(c.last) && len(sent) < containerDepth; at += containerRun {
			var b []byte
			for i := range containerRun {
				c.number++
				c.last[at+i] = c.number
				b = append(b, containerBytes(c.number)...)
			}
			sent = append(sent, c.o.writes(t, uint64(at)*containerPiece, b, false))
		}
		for _, s := range sent { // held for a while where the journal is behind
			if f := s.answered(t); f.err != nil || f.status != smbOK {
				t.Fatalf("a WRITE that fills the container was answered %v, want STATUS_SUCCESS", f)
			}
		}
	}
}

// overwrites sends a WRITE to each of containerDepth pieces, at random.
func (c *container) overwrites(t *testing.T) []containerWrite {
	t.Helper()
	taken := map[int]bool{}
	var sent []containerWrite
	for len(sent) < containerDepth {
		p := c.rnd.IntN(len(c.last))
		if taken[p] {
			continue
		}
		taken[p] = true
		c.number++
		sent = append(sent, containerWrite{c.o.writes(t, uint64(p)*containerPiece, containerBytes(c.number), false), p, c.number})
	}
	return sent
}

// settles has each of sent answered a success.
func (c *container) settles(t *testing.T, sent []containerWrite) {
	t.Helper()
	for _, w := range sent {
		if f := w.answered(t); f.err != nil || f.status != smbOK {
			t.Fatalf("the WRITE %d, of piece %d, was answered %v, want STATUS_SUCCESS", w.number, w.piece, f)
		}
		c.last[w.piece] = w.number
		delete(c.adrift, w.piece) // an earlier one, which must not land over it
	}
}

// loses closes the connection under sent. A WRITE whose reply the client has not read by then
// may have been made or not.
func (c *container) loses(t *testing.T, sent []containerWrite) {
	t.Helper()
	if err := c.o.conn.Close(); err != nil {
		t.Fatalf("close the connection: %v", err)
	}
	for _, w := range sent {
		switch f := w.answered(t); {
		case f.err != nil:
			c.adrift[w.piece] = w.number
		case f.status == smbOK:
			c.last[w.piece] = w.number
		default:
			t.Fatalf("the WRITE %d, of piece %d, was answered %v, want STATUS_SUCCESS or no reply", w.number, w.piece, f)
		}
	}
}

// has reads the first pieces of the container through its handle, and holds each to the last
// WRITE of it that was answered, or to a later one that was adrift.
func (c *container) has(t *testing.T, after string, pieces int) {
	t.Helper()
	for at := 0; at < pieces; {
		first := at
		var sent []*smbSent
		for ; at < pieces && len(sent) < containerDepth; at += containerRun {
			sent = append(sent, c.o.reads(t, uint64(at)*containerPiece, containerRun*containerPiece))
		}
		for i, s := range sent {
			f := s.answered(t)
			if f.err != nil || f.status != smbOK {
				t.Fatalf("a READ after %s was answered %v, want STATUS_SUCCESS", after, f)
			}
			data := smbDataRead(f.body)
			for p := first + i*containerRun; p < min(first+(i+1)*containerRun, pieces); p++ {
				got := data[:containerPiece]
				data = data[containerPiece:]
				number := binary.LittleEndian.Uint64(got) >> 16
				if number != c.last[p] && (number == 0 || number != c.adrift[p]) || !bytes.Equal(got, containerBytes(number)) {
					t.Fatalf("piece %d after %s holds the WRITE %d, whole: %t; want the WRITE %d, or %d if not 0, whose reply was lost",
						p, after, number, bytes.Equal(got, containerBytes(number)), c.last[p], c.adrift[p])
				}
				c.last[p] = number
				delete(c.adrift, p)
			}
		}
	}
}

// cuts gives the container the size end, through its handle.
func (c *container) cuts(t *testing.T, end uint64) {
	t.Helper()
	body := smbSetInfoBody(c.o.id, smbFileEnd, binary.LittleEndian.AppendUint64(nil, end))
	c.o.sends(t, smbSetInfo, 1, body).atOnce(t, "a SET_INFO of the container's size", smbOK)
}

// reads sends a READ of n bytes at off of o's file, which pays a credit for each 64 KiB
// (MS-SMB2 2.2.19).
func (o *smbOpen) reads(t *testing.T, off uint64, n int) *smbSent {
	t.Helper()
	const fixed, perCredit = 48, 64 << 10
	b := make([]byte, fixed+1)
	b[0] = fixed + 1
	binary.LittleEndian.PutUint32(b[4:], uint32(n))
	binary.LittleEndian.PutUint64(b[8:], off)
	copy(b[16:], o.id)
	return o.sends(t, smbReadCommand, uint16((n-1)/perCredit+1), b)
}

// smbDataRead is the data of a READ's reply, whose body is body (MS-SMB2 2.2.20); nil of one
// that has none.
func smbDataRead(body []byte) []byte {
	const header, dataAt = 64, 16
	if len(body) < dataAt {
		return nil
	}
	return body[int(body[2])-header:][:binary.LittleEndian.Uint32(body[4:])]
}
