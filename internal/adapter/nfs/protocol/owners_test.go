package protocol

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The senders the tests send as: a ticket's principal and a claimed uid.
var (
	ticketSender = Sender{Proof: vfs.ProofTicket, Principal: vfs.Principal{Kind: 1, ID: [16]byte{15: 7}}}
	claimSender  = Sender{Proof: vfs.ProofClaimed, UID: 1000}
)

// stateKey is a key under a stateid whose other field is all b.
func stateKey(b byte) OwnerKey {
	var k OwnerKey
	for i := range k.Other {
		k.Other[i] = b
	}
	return k
}

// keep keeps reply under k at seqid with sum, sent by s, as a request that
// missed does: its Last first, then its Keep, of size bytes.
func keep(t *testing.T, o *Owners, k OwnerKey, seqid uint32, sum uint64, s Sender, reply any, size int, spent bool) {
	t.Helper()
	if got, ok, err := o.Last(t.Context(), k, seqid, sum, s); ok || err != nil {
		t.Fatalf("Last of %+v at seqid %d answered %v, %v, %v; want a miss to keep it", k, seqid, got, ok, err)
	}
	o.Keep(k, seqid, sum, s, reply, size, spent)
}

// hit is the reply o answers for k at seqid with sum from s, failing t on a
// miss.
func hit(t *testing.T, o *Owners, k OwnerKey, seqid uint32, sum uint64, s Sender) any {
	t.Helper()
	got, ok, err := o.Last(t.Context(), k, seqid, sum, s)
	if !ok || err != nil {
		if err == nil {
			o.Pass(k)
		}
		t.Fatalf("Last of %+v at seqid %d answered a miss, %v; want its kept reply", k, seqid, err)
	}
	return got
}

// missed reports whether o answers k at seqid with sum from s a miss, ending
// the turn a miss takes.
func missed(t *testing.T, o *Owners, k OwnerKey, seqid uint32, sum uint64, s Sender) bool {
	t.Helper()
	_, ok, err := o.Last(t.Context(), k, seqid, sum, s)
	if err != nil {
		t.Fatalf("Last of %+v: %v", k, err)
	}
	if !ok {
		o.Pass(k)
	}
	return !ok
}

// ownersBalanced checks o's charge is what its entries cost, what b holds, and at
// most o's ceiling, and that each entry sits in its list.
func ownersBalanced(t *testing.T, o *Owners, b *resources.Budget) {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	var sum int64
	for _, e := range o.m {
		sum += e.cost
	}
	if sum != o.charged || o.charged != b.Reserved() || o.charged > o.ceiling {
		t.Errorf("entries cost %d, the table charged %d, the budget holds %d, the ceiling %d: want the three equal, under the ceiling", sum, o.charged, b.Reserved(), o.ceiling)
	}
	if n := o.spent.Len() + o.live.Len(); n != len(o.m) {
		t.Errorf("the lists hold %d entries, the map %d", n, len(o.m))
	}
}

// A kept reply answers only a request under its key at its seqid with its
// arguments' hash and its sender; a key keeps one entry, which the next Keep
// under it replaces, returning the first's charge.
func TestOwnersAnswerOnlyTheRequestTheyKept(t *testing.T) {
	b := resources.NewBudget("connection", 1<<20)
	o := NewOwners(b, 1<<20)
	k := OwnerKey{Client: 7, Owner: "oo"}
	keep(t, o, k, 5, 0xa1, ticketSender, "five", 100, false)
	if got := hit(t, o, k, 5, 0xa1, ticketSender); got != "five" {
		t.Errorf("the hit answered %v, want five", got)
	}
	for _, m := range []struct {
		name  string
		k     OwnerKey
		seqid uint32
		sum   uint64
		s     Sender
	}{
		{"another seqid", k, 6, 0xa1, ticketSender},
		{"another hash", k, 5, 0xa2, ticketSender},
		{"another sender", k, 5, 0xa1, claimSender},
		{"another protection", k, 5, 0xa1, Sender{Proof: vfs.ProofTicket, Protection: vfs.ProtectionPrivacy, Principal: ticketSender.Principal}},
		{"another address", k, 5, 0xa1, Sender{Proof: vfs.ProofTicket, Principal: ticketSender.Principal, Addr: netip.MustParseAddr("192.0.2.9")}},
		{"another owner", OwnerKey{Client: 7, Owner: "op"}, 5, 0xa1, ticketSender},
		{"another client", OwnerKey{Client: 8, Owner: "oo"}, 5, 0xa1, ticketSender},
		{"a stateid", stateKey(1), 5, 0xa1, ticketSender},
	} {
		if !missed(t, o, m.k, m.seqid, m.sum, m.s) {
			t.Errorf("%s: answered from the table, want a miss", m.name)
		}
	}
	keep(t, o, k, 6, 0xb1, ticketSender, "six", 40, false)
	if !missed(t, o, k, 5, 0xa1, ticketSender) {
		t.Error("the replaced reply at seqid 5 still answers")
	}
	if got := hit(t, o, k, 6, 0xb1, ticketSender); got != "six" {
		t.Errorf("the hit answered %v, want six", got)
	}
	if want := int64(40+len(k.Owner)) + ownerEntryCost; b.Reserved() != want {
		t.Errorf("the budget holds %d bytes, want %d: one entry, its reply and owner bytes", b.Reserved(), want)
	}
	ownersBalanced(t, o, b)
}

// Full under its own ceiling, the table evicts the least recently used spent
// entry first, then the least recently used live one, each eviction the
// named value its list says, and its charge never passes the ceiling; a hit
// makes an entry the most recently used, and a reply larger than the ceiling
// is kept nowhere and evicts nothing.
func TestOwnersEvictSpentFirstThenLiveUnderTheirCeiling(t *testing.T) {
	b := resources.NewBudget("connection", 1<<20)
	o := NewOwners(b, 3*ownerEntryCost)
	type evicted struct {
		k   OwnerKey
		why eviction
	}
	var got []evicted
	o.onEvict(func(k OwnerKey, why eviction) { got = append(got, evicted{k, why}) })
	step := func(k OwnerKey, spent bool) {
		t.Helper()
		keep(t, o, k, 1, 1, ticketSender, nil, 0, spent)
		ownersBalanced(t, o, b)
	}
	l1, s1, l2, l3, l4, l5 := stateKey(1), stateKey(2), stateKey(3), stateKey(4), stateKey(5), stateKey(6)
	step(l1, false)
	step(s1, true)
	step(l2, false)
	step(l3, false) // evicts s1, the one spent
	step(l4, false) // evicts l1, the oldest live
	hit(t, o, l2, 1, 1, ticketSender)
	step(l5, false) // evicts l3: l2 was just used
	want := []evicted{{s1, evictedSpent}, {l1, evictedLive}, {l3, evictedLive}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("evicted %v, want %v", got, want)
	}
	for _, k := range []OwnerKey{l2, l4, l5} {
		hit(t, o, k, 1, 1, ticketSender)
	}
	got = nil
	keep(t, o, stateKey(9), 1, 1, ticketSender, nil, int(3*ownerEntryCost), false)
	if len(got) != 0 || !missed(t, o, stateKey(9), 1, 1, ticketSender) {
		t.Errorf("a reply past the ceiling evicted %v and is kept: %v; want nothing evicted, nothing kept", got, !missed(t, o, stateKey(9), 1, 1, ticketSender))
	}
	ownersBalanced(t, o, b)
}

// Full on its budget, which the table shares, the table evicts until the new
// entry's charge fits, spent entries first, and keeps nothing where even an
// empty table does not fit it, its charges all returned.
func TestOwnersEvictForTheBudget(t *testing.T) {
	b := resources.NewBudget("connection", 4*ownerEntryCost)
	o := NewOwners(b, 1<<20)
	var got []OwnerKey
	o.onEvict(func(k OwnerKey, _ eviction) { got = append(got, k) })
	other, err := b.Reserve(2 * ownerEntryCost) // what another holder of the budget, a session, holds
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	keep(t, o, stateKey(1), 1, 1, ticketSender, nil, 0, false)
	keep(t, o, stateKey(2), 1, 1, ticketSender, nil, 0, true)
	keep(t, o, stateKey(3), 1, 1, ticketSender, nil, 0, false)
	if fmt.Sprint(got) != fmt.Sprint([]OwnerKey{stateKey(2)}) {
		t.Errorf("evicted %v, want the spent %v alone", got, stateKey(2))
	}
	got = nil
	keep(t, o, stateKey(4), 1, 1, ticketSender, nil, int(3*ownerEntryCost), false)
	if fmt.Sprint(got) != fmt.Sprint([]OwnerKey{stateKey(1), stateKey(3)}) || !missed(t, o, stateKey(4), 1, 1, ticketSender) {
		t.Errorf("evicted %v for a reply the budget cannot hold beside the other holder, want both live entries and nothing kept", got)
	}
	if b.Reserved() != 2*ownerEntryCost {
		t.Errorf("the budget holds %d bytes, want the other holder's %d alone", b.Reserved(), 2*ownerEntryCost)
	}
}

// DropClient drops the entries kept under the client's open owners, and none
// kept under a stateid or under another client's owner, returning their
// charge.
func TestOwnersDropClientDropsItsOpenOwnersAlone(t *testing.T) {
	b := resources.NewBudget("connection", 1<<20)
	o := NewOwners(b, 1<<20)
	mine := []OwnerKey{{Client: 7, Owner: "a"}, {Client: 7, Owner: ""}}
	kept := []OwnerKey{{Client: 8, Owner: "a"}, stateKey(7)}
	for _, k := range append(append([]OwnerKey{}, mine...), kept...) {
		keep(t, o, k, 1, 1, claimSender, k, 10, false)
	}
	o.DropClient(7)
	for _, k := range mine {
		if !missed(t, o, k, 1, 1, claimSender) {
			t.Errorf("%+v still answers after its client's DropClient", k)
		}
	}
	for _, k := range kept {
		if got := hit(t, o, k, 1, 1, claimSender); got != k {
			t.Errorf("%+v answered %v, want its own reply", k, got)
		}
	}
	ownersBalanced(t, o, b)
}

// Close returns every entry's charge, spent and live, to the budget, and a
// request still running when it ran keeps nothing at its Keep: the budget
// holds only what another holder took.
func TestOwnersCloseReturnsEveryCharge(t *testing.T) {
	b := resources.NewBudget("connection", 1<<20)
	other, err := b.Reserve(ownerEntryCost)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	o := NewOwners(b, 1<<20)
	keep(t, o, OwnerKey{Client: 7, Owner: "a"}, 1, 1, claimSender, "live", 10, false)
	keep(t, o, stateKey(1), 1, 1, claimSender, "spent", 10, true)
	running := stateKey(2)
	if _, ok, err := o.Last(t.Context(), running, 1, 1, claimSender); ok || err != nil {
		t.Fatalf("Last of the running request answered %v, %v; want a miss", ok, err)
	}
	o.Close()
	o.Keep(running, 1, 1, claimSender, "late", 10, false)
	if got := b.Reserved(); got != ownerEntryCost {
		t.Errorf("after Close and a late Keep the budget holds %d bytes, want the other holder's %d alone", got, ownerEntryCost)
	}
	for _, k := range []OwnerKey{{Client: 7, Owner: "a"}, stateKey(1), running} {
		if !missed(t, o, k, 1, 1, claimSender) {
			t.Errorf("%+v answers a reply after Close", k)
		}
	}
}

// A request under a key waits while another under the same key runs, from
// its Last to its Keep, and is then answered the reply kept; one under
// another key does not wait. After a Pass the waiter misses and takes the
// turn itself, and a waiter whose context ends returns its error, holding no
// turn.
func TestARequestWaitsForItsKeysTurn(t *testing.T) {
	b := resources.NewBudget("connection", 1<<20)
	o := NewOwners(b, 1<<20)
	waiting := make(chan OwnerKey, 4)
	o.onWait(func(k OwnerKey) { waiting <- k })
	k := stateKey(1)
	type answer struct {
		reply any
		ok    bool
		err   error
	}
	last := func(ctx context.Context, seqid uint32) chan answer {
		ch := make(chan answer, 1)
		go func() {
			r, ok, err := o.Last(ctx, k, seqid, uint64(seqid), ticketSender)
			ch <- answer{r, ok, err}
		}()
		return ch
	}
	awaitWaiting := func() {
		t.Helper()
		select {
		case got := <-waiting:
			if got != k {
				t.Fatalf("a Last waits on %+v, want %+v", got, k)
			}
		case <-time.After(time.Minute):
			t.Fatal("the second Last never waited")
		}
	}
	awaitAnswer := func(ch chan answer) answer {
		t.Helper()
		select {
		case a := <-ch:
			return a
		case <-time.After(time.Minute):
			t.Fatal("the waiting Last never returned")
		}
		return answer{}
	}

	if _, ok, err := o.Last(t.Context(), k, 3, 3, ticketSender); ok || err != nil {
		t.Fatalf("the first Last answered %v, %v; want a miss", ok, err)
	}
	second := last(t.Context(), 3)
	awaitWaiting()
	if !missed(t, o, stateKey(2), 3, 3, ticketSender) {
		t.Error("a Last under another key was answered from the table")
	}
	o.Keep(k, 3, 3, ticketSender, "closed", 0, true)
	if a := awaitAnswer(second); !a.ok || a.err != nil || a.reply != "closed" {
		t.Errorf("the waiter answered %+v, want the kept reply", a)
	}

	if _, ok, err := o.Last(t.Context(), k, 4, 4, ticketSender); ok || err != nil {
		t.Fatalf("a Last at seqid 4 answered %v, %v; want a miss", ok, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancelled := last(ctx, 4)
	awaitWaiting()
	cancel()
	if a := awaitAnswer(cancelled); a.ok || !errors.Is(a.err, context.Canceled) {
		t.Errorf("the cancelled waiter answered %+v, want its context's error", a)
	}
	third := last(t.Context(), 4)
	awaitWaiting()
	o.Pass(k)
	if a := awaitAnswer(third); a.ok || a.err != nil {
		t.Errorf("the waiter after a Pass answered %+v, want a miss", a)
	}
	// The third holds the turn now: a fourth waits until it ends.
	fourth := last(t.Context(), 4)
	awaitWaiting()
	o.Pass(k)
	if a := awaitAnswer(fourth); a.ok || a.err != nil {
		t.Errorf("the fourth answered %+v, want a miss", a)
	}
	o.Pass(k)
	ownersBalanced(t, o, b)
}

// 64 owners send their requests in turn, each also retransmitted at once by
// a second goroutine, half the owners kept under an open owner of one client
// and half under a stateid, under -race: each request runs exactly once, its
// retransmission answered the reply it kept, and the charge balances; once
// the client's DropClient and every stateid's entry are gone, nothing is
// held. A profile run reports the table's mutex and the turns' waits (rule
// of RFC 20 section 6.9):
//
//	go test -run TestOwnersUnder64ParallelOwners -mutexprofile m.out \
//	  -blockprofile b.out ./internal/adapter/nfs/protocol/
func TestOwnersUnder64ParallelOwners(t *testing.T) {
	const owners, steps = 64, 200
	b := resources.NewBudget("connection", 1<<30)
	o := NewOwners(b, 1<<30)
	keys := make([]OwnerKey, owners)
	for i := range keys {
		if i%2 == 0 {
			keys[i] = OwnerKey{Client: 1, Owner: fmt.Sprintf("owner-%d", i)}
		} else {
			keys[i] = stateKey(byte(i))
		}
	}
	var runs [owners][steps]atomic.Int32
	var wg sync.WaitGroup
	for i, k := range keys {
		// Each sender's turn to step, so a retransmission never trails its
		// request by a step: the two meet at every seqid.
		turns := [2]chan struct{}{make(chan struct{}, 1), make(chan struct{}, 1)}
		for g := range 2 {
			wg.Go(func() {
				for seq := range steps {
					sum := uint64(i)<<32 | uint64(seq)
					reply, ok, err := o.Last(context.Background(), k, uint32(seq), sum, ticketSender)
					switch {
					case err != nil:
						t.Errorf("owner %d seqid %d: %v", i, seq, err)
					case ok && reply != sum:
						t.Errorf("owner %d seqid %d answered %v, want %d", i, seq, reply, sum)
					case !ok:
						runs[i][seq].Add(1)
						o.Keep(k, uint32(seq), sum, ticketSender, sum, seq%64, seq%3 == 0)
					}
					turns[1-g] <- struct{}{}
					<-turns[g]
				}
			})
		}
	}
	wg.Wait()
	for i := range runs {
		for seq := range runs[i] {
			if n := runs[i][seq].Load(); n != 1 {
				t.Errorf("owner %d's request at seqid %d ran %d times, want once", i, seq, n)
			}
		}
	}
	ownersBalanced(t, o, b)
	o.DropClient(1)
	o.mu.Lock()
	for k, e := range o.m {
		if k.Client == 1 {
			t.Errorf("%+v is kept after its client's DropClient", k)
		}
		o.drop(e)
	}
	o.mu.Unlock()
	if r := b.Reserved(); r != 0 {
		t.Errorf("the emptied table leaves %d bytes reserved, want 0", r)
	}
}
