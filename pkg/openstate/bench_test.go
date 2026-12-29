package openstate

import (
	"fmt"
	"runtime"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/vfs/caps"
)

// BenchmarkHeapPerState reports the heap the table holds per open, per lock
// range and per client, each the growth of the live heap over n of them
// made in one table, divided by n. An open is each on a file of its own, so
// it counts its file's entry; the ranges are one owner's, on one file.
func BenchmarkHeapPerState(b *testing.B) {
	const n = 4096
	for _, c := range []struct {
		unit string
		make func(b *testing.B, tab *Table, who Caller)
	}{
		{"B/open", func(b *testing.B, tab *Table, who Caller) {
			for range n {
				if _, err := tab.Opens().Open(ctx, who, in(1), OpenRequest{Access: rd}); err != nil {
					b.Fatal(err)
				}
			}
		}},
		{"B/range", func(b *testing.B, tab *Table, who Caller) {
			file, lo := in(1), owner(who, "lo")
			for i := range uint64(n) {
				if _, err := tab.Locks().Lock(ctx, who, file, LockReq{Owner: lo, Open: none, Ranges: []LockRange{x(2*i, 1)}}); err != nil {
					b.Fatal(err)
				}
			}
		}},
		{"B/client", func(b *testing.B, tab *Table, _ Caller) {
			for i := range n {
				benchClient(b, tab, fmt.Sprint("c", i))
			}
		}},
	} {
		b.Run(c.unit[2:], func(b *testing.B) {
			var grew int64
			for range b.N {
				tab := benchTable(b)
				who := benchClient(b, tab, "who")
				before := liveHeap()
				c.make(b, tab, who)
				grew += int64(liveHeap()) - int64(before)
				runtime.KeepAlive(tab)
				tab.Stop()
			}
			b.ReportMetric(float64(grew)/float64(b.N*n), c.unit)
		})
	}
}

// BenchmarkChannel is the check of a request's I/O through its open, alone and, as
// every SMB 3.x request makes it, between the request's entry into the open's channel
// sequence and its leaving it: one goroutine on one file, 64 on 64 files, and 64 while
// other machines' sessions end, each of which walks the 10⁵ references of an idle
// client's opens under the index lock an entry takes three times. RFC 14 §13.3 has
// locks on 64 files do 0.8 x cores times what one goroutine's do; the index's one
// mutex keeps I/O below what one does, with the check and without.
func BenchmarkChannel(b *testing.B) {
	const files, idle = 64, 100_000
	for _, checked := range []bool{false, true} {
		for _, c := range []struct {
			name      string
			on        int
			departing bool
		}{{"1", 1, false}, {"64", files, false}, {"64 beside departures", files, true}} {
			name := "io/" + c.name
			if checked {
				name = "channel/" + c.name
			}
			b.Run(name, func(b *testing.B) {
				tab := benchTable(b)
				defer tab.Stop()
				who := benchMachine(b, tab, "who")
				var on [files]FileKey
				var opens [files]Open
				for i := range on {
					on[i] = in(1)
					res, err := tab.Opens().Open(ctx, who, on[i], OpenRequest{Access: rd | wr, Session: s1, Channel: 1})
					if err != nil {
						b.Fatal(err)
					}
					opens[i] = res.Open
				}
				request := func(i int) error {
					if checked {
						stale, leave, err := tab.Opens().Channel(ctx, who, opens[i].ID, 1, false)
						if err != nil || stale {
							return fmt.Errorf("stale %t: %w", stale, err)
						}
						defer leave()
					}
					return tab.Checks().CheckIO(ctx, who, on[i], byID(opens[i]), br(0, 1), entity.ReadData)
				}
				if c.departing {
					away := benchMachine(b, tab, "away")
					for range idle {
						if _, err := tab.Opens().Open(ctx, away, in(1), OpenRequest{Access: rd, Session: s1}); err != nil {
							b.Fatal(err)
						}
					}
					stop, done := make(chan struct{}), make(chan struct{})
					go func() {
						defer close(done)
						for i := 0; ; i++ {
							select {
							case <-stop:
								return
							default:
							}
							left, err := connectMachine(tab, fmt.Sprint("left", i))
							var rec Client
							if err == nil {
								rec, err = tab.Clients().AddSession(ctx, left.Client, nodeOf(s1), nil, nil)
							}
							if err == nil {
								_, err = tab.Clients().Disconnect(ctx, left.Client, s1, SessionEnd{Last: true, Gen: rec.Reach.GenOf(nodeOf(s1))})
							}
							if err != nil {
								b.Error(err)
								return
							}
						}
					}()
					defer func() { close(stop); <-done }()
				}
				b.ReportAllocs()
				b.ResetTimer()
				var wg sync.WaitGroup
				for i := range c.on {
					wg.Go(func() {
						for range (b.N + i) / c.on { // b.N in all
							if err := request(i); err != nil {
								b.Error(err)
								return
							}
						}
					})
				}
				wg.Wait()
			})
		}
	}
}

// benchTable is a started table over a fresh in-memory store, serving shard
// 1, with no cap a benchmark reaches.
func benchTable(b *testing.B) *Table {
	db, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		b.Fatal(err)
	}
	st, err := metadata.Open(ctx, db)
	if err != nil {
		b.Fatal(err)
	}
	tab, err := New(Deps{Records: st, Clients: st.Clients(), Opens: st.Opens(), Entries: st.Namespace(), Node: entity.NodeID{15: 1}, Clock: &fakeClock{}, Rand: newSeeded(b.Name())})
	if err != nil {
		b.Fatal(err)
	}
	for k := range tab.caps {
		tab.caps[k] = 1 << 30
	}
	if err := tab.Start(ctx, &recordingSink{}, (&orderLog{}).order); err != nil {
		b.Fatal(err)
	}
	if err := tab.Recovery().ServeShard(ctx, entity.ShareID{}, 1, instances.Add(1)); err != nil {
		b.Fatal(err)
	}
	return tab
}

// benchClient connects an NFSv4 client named name and answers a caller of it.
func benchClient(b *testing.B, tab *Table, name string) Caller {
	c := nfs(name, 1, entity.NewUser())
	p, err := tab.Clients().Propose(ctx, c, addr)
	if err != nil {
		b.Fatal(err)
	}
	id, _, err := tab.Clients().Connect(ctx, c, &p)
	if err != nil {
		b.Fatal(err)
	}
	return Caller{Client: id, Principal: c.Owner}
}

// benchMachine connects the SMB client of the machine name and answers a caller of it.
func benchMachine(b *testing.B, tab *Table, name string) Caller {
	who, err := connectMachine(tab, name)
	if err != nil {
		b.Fatal(err)
	}
	return who
}

// connectMachine is benchMachine for a goroutine that may not end the benchmark.
func connectMachine(tab *Table, name string) (Caller, error) {
	c := smbMachine(name)
	p, err := tab.Clients().Propose(ctx, c, addr)
	if err != nil {
		return Caller{}, err
	}
	id, _, err := tab.Clients().Connect(ctx, c, &p)
	return Caller{Client: id, Principal: entity.NewUser(), Sessioned: true, Caps: caps.SMBCaps}, err
}

// liveHeap is the heap still reachable after a collection.
func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}
