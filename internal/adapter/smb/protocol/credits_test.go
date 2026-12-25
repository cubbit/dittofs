package protocol

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
)

// client is a client's own count of its connection's credits, a set: the IDs
// it was granted and has not used.
type client struct {
	ids  map[uint64]bool
	next uint64 // the ID after the highest granted
}

func newClient() *client { return &client{ids: map[uint64]bool{0: true}, next: 1} }

func (c *client) granted(n uint16) {
	for range n {
		c.ids[c.next] = true
		c.next++
	}
}

// lowest is the lowest ID the client holds, and next where it holds none.
func (c *client) lowest() uint64 {
	low := c.next
	for id := range c.ids {
		low = min(low, id)
	}
	return low
}

// Over random requests of random charges, in any order, some with an ID used
// before or never granted, and random asks, the window takes exactly the
// requests whose every ID the client holds. Each reply grants what is asked, at
// least 1, unless the client would then hold and be owed more than 512, or its
// IDs span more than 1024, and leaves it one at least. An interim that withholds
// grants no more than that one, and its final reply the rest (RFC 22 section
// 3.3, MS-SMB2 3.3.1.1, 3.3.1.2).
func TestTheWindowIsTheClientsCredits(t *testing.T) {
	const target, span = 512, 1024
	var full, wide, last int
	for seed := range uint64(40) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		var w credits
		c := newClient()
		hold := seed%4 == 0 // the client leaves its lowest ID unused
		var asks []uint16   // of the requests taken and not answered
		var finals []uint16 // what each withheld interim owes
		owed := 0
		// A quarter of the runs withhold every time and answer few of the
		// finals, which is what leaves a client one credit at a time.
		withheld, answered := []int{0, 0, 12, 4}[seed%4], []int{1, 1, 100, 8}[seed%4]
		for step := range 4000 {
			low := c.lowest()
			if rnd.IntN(5) < 3 {
				id, charge := low+rnd.Uint64N(c.next-low+3), uint16(1+rnd.IntN(4))
				if rnd.IntN(20) == 0 {
					id, charge = rnd.Uint64(), uint16(rnd.Uint32())|1
				}
				if hold && id == low {
					continue
				}
				want := true
				for i := range uint64(charge) {
					want = want && c.ids[id+i]
				}
				if got := w.take(id, charge); got != want {
					t.Fatalf("seed %d, step %d: a request of %d IDs from %d taken %v, want %v", seed, step, charge, id, got, want)
				}
				if want {
					for i := range uint64(charge) {
						delete(c.ids, id+i)
					}
					asks = append(asks, uint16(rnd.IntN(9)*rnd.IntN(120)))
				}
				continue
			}
			if len(finals) > 0 && rnd.IntN(answered) == 0 {
				i := rnd.IntN(len(finals))
				w.settle(finals[i])
				c.granted(finals[i])
				owed -= int(finals[i])
				finals = slices.Delete(finals, i, i+1)
				continue
			}
			if len(asks) == 0 {
				continue
			}
			i := rnd.IntN(len(asks))
			ask := asks[i]
			asks = slices.Delete(asks, i, i+1)
			held, ids := len(c.ids), int(c.next-low)
			want := min(max(int(ask), 1), target-held-owed, span-ids-owed)
			switch want {
			case target - held - owed:
				full++
			case span - ids - owed:
				wide++
			}
			kept := 0 // what an interim that withholds still grants
			if held == 0 {
				kept = 1
				if owed == target-1 {
					last++
				}
			}
			if rnd.IntN(12) < withheld {
				now, rest := w.withhold(ask)
				if int(now) != kept || int(now+rest) != want {
					t.Fatalf("seed %d, step %d: asked %d with %d held over %d IDs and %d owed, an interim granted %d and owes %d, want %d and %d", seed, step, ask, held, ids, owed, now, rest, kept, want-kept)
				}
				c.granted(now)
				finals = append(finals, rest)
				owed += int(rest)
			} else {
				got := w.grant(ask)
				if int(got) != want {
					t.Fatalf("seed %d, step %d: asked %d with %d held over %d IDs and %d owed, granted %d, want %d", seed, step, ask, held, ids, owed, got, want)
				}
				c.granted(got)
			}
			if len(c.ids)+owed > target || len(c.ids) == 0 {
				t.Fatalf("seed %d, step %d: a reply left the client %d credits with %d owed", seed, step, len(c.ids), owed)
			}
		}
	}
	if full == 0 || wide == 0 || last == 0 {
		t.Errorf("the runs met the target %d times, the span %d, and a client with none and 511 owed %d; want each", full, wide, last)
	}
}

// A request takes every ID its charge covers or none, at both edges of the
// window (MS-SMB2 3.3.5.2.3).
func TestAChargeTakesAllItsIDsOrNone(t *testing.T) {
	window := func() *credits { // IDs 1 to 8 granted, 4 used
		c := new(credits)
		if !c.take(0, 1) || c.grant(8) != 8 || !c.take(4, 1) {
			t.Fatal("the window's first requests")
		}
		return c
	}
	for _, r := range []struct {
		name   string
		id     uint64
		charge uint16
		want   bool
	}{
		{"up to the last", 5, 4, true},
		{"past the last", 5, 5, false},
		{"the last", 8, 1, true},
		{"the one after", 9, 1, false},
		{"from the lowest", 1, 3, true},
		{"over a used one", 1, 4, false},
		{"from a used one", 4, 2, false},
		{"below the lowest", 0, 1, false},
		{"across the last ID there is", ^uint64(0), 2, false},
	} {
		c := window()
		if got := c.take(r.id, r.charge); got != r.want {
			t.Errorf("%s: taken %v, want %v", r.name, got, r.want)
		}
		if _, held := c.span(); r.want != (held == 7-uint64(r.charge)) || !r.want && held != 7 {
			t.Errorf("%s: %d credits held after it, of 7", r.name, held)
		}
	}
}

// A request spends its CreditCharge once its connection has a dialect, and 1
// before it and where the field is 0.
func TestChargeIsTheHeaders(t *testing.T) {
	for _, c := range []struct {
		dialect uint16
		field   byte
		want    uint16
	}{{0, 9, 1}, {0x0210, 0, 1}, {0x0210, 1, 1}, {0x0311, 128, 128}} {
		conn := &Conn{}
		if c.dialect != 0 {
			conn.Negotiated.Store(NewNegotiated(c.dialect, 0, [16]byte{}, nil, nil))
		}
		msg := request(cmdRead, 0, 0, 1, 8, 0)
		msg[6] = c.field
		h, err := headerStage{conn}.Decode(&resources.Buf{B: msg}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := h.(*header).charge(); got != c.want {
			t.Errorf("a CreditCharge of %d at dialect %#x spends %d, want %d", c.field, c.dialect, got, c.want)
		}
	}
}

// A reply encoded a second time, as a status alone in place of results that
// did not encode, grants what the first did, and the client is granted it
// once. A header refused at decode spends its ID when it is answered.
func TestAReplyGrantsItsCreditsOnce(t *testing.T) {
	conn := &Conn{}
	hs := headerStage{conn}
	bad := request(cmdRead, 0, 0, 0, 8, 0)
	bad[4] = 65 // StructureSize
	h, err := hs.Decode(&resources.Buf{B: bad}, 0)
	if err == nil || h == nil {
		t.Fatalf("a StructureSize of 65 decodes %v, %v; want a header and its refusal", h, err)
	}
	for range 2 {
		var out resources.Buf
		if err := hs.Encode(h, 0, &out); err != nil {
			t.Fatal(err)
		}
		if out.B[14] != 8 || out.B[15] != 0 {
			t.Errorf("the reply grants % x, want the 8 credits asked", out.B[14:16])
		}
	}
	if span, held := conn.credits.span(); span != 8 || held != 8 {
		t.Errorf("the client holds %d credits over %d IDs, want the 8 granted", held, span)
	}
}

// A connection's flow holds a request for each credit of the target and no
// more, as core asks of a flow (RFC 20 section 6.3).
func TestFlowConformance(t *testing.T) {
	h, err := headerStage{&Conn{}}.Decode(&resources.Buf{B: request(cmdRead, 0, 0, 1, 8, 0)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	adaptertest.FlowConformance(t, func() core.FlowControl { return New(newRouter().table).NewConn(nil).Flow }, h, 512)
}
