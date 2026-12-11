//go:build nfs_hotpath

package node_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/benchdir"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// BenchmarkHotPath times NFS requests end to end on one whole node: the
// scripted client on loopback, the NFS adapter, vfs.Service, the engine, the
// journal and the metadata store over Badger, every one of them real, the
// journal and Badger syncing to a directory under hotDirEnv on the host's
// clock (nodetest.Device). Each case runs serial, one connection and one
// request outstanding, reporting the requests' p50 and p99 beside ns/op, and
// parallel, hotConns connections each on files of its own.
//
// Beside each case's time it reports the node's own series, read before and
// after the timed loop, as each layer's mean per run: nfs-ns/op is the time
// the adapter spends around the service call, every stage of
// adapter_wire_seconds summed; engine-read-ns/op is engine_read_seconds;
// lock-wait-ns/op is engine_lock_wait_seconds, the contended takes of a
// file's state lock; journal-sync-ns/op and syncs/op are the journal's syncs;
// store-txns/op is the metadata store's write transactions, each waiting for a
// Badger sync, alone or shared with those committing beside it.
// The service, the engine's write and commit path, the journal's append and
// the metadata store time nothing of their own today: in a serial row, what
// the request took past these series is theirs and loopback's, and the CPU
// profile splits it. A parallel row's series sum each request's own time
// while its ns/op is wall time over the requests, so there the series can
// exceed ns/op and nothing subtracts. A journal sync in the background can
// fall in any row's window and count in it: the after read waits for the
// adapter to be idle, not the journal.
//
// Its figures compare only against the same host's.
func BenchmarkHotPath(b *testing.B) {
	hb := newHotBench(b)
	for _, v := range hotVersions {
		b.Run("vers="+v.name, func(b *testing.B) {
			for _, m := range []struct {
				name   string
				serial bool
			}{{"serial", true}, {"parallel", false}} {
				b.Run("mode="+m.name, func(b *testing.B) {
					for _, c := range hotCases() {
						if v.v41 && !c.v41 {
							continue
						}
						b.Run(c.name, func(b *testing.B) { hb.run(b, v.v41, m.serial, c) })
					}
				})
			}
		})
	}
}

// The environment BenchmarkHotPath reads: the directory on the device under
// test, without which it skips, and the scale.
const (
	hotDirEnv   = "DITTOFS_BENCH_DIR"
	hotScaleEnv = "DITTOFS_STRESS_SCALE"
)

// hotFullSpares is the journal's default append streams, and so its default
// spare target, which the full scale sets and waits for.
const hotFullSpares = 16

// hotConns is the parallel mode's connections, each its own client on its
// own files.
const hotConns = 8

// The bounds of the benchmark's waits, real-time backstops: the node's
// readiness and its spare pool, which at full scale makes gigabytes, and one
// reply. hotPoll is the pause between two polls of a condition.
const (
	hotBackstop   = 30 * time.Minute
	hotReplyBound = time.Minute
	hotPoll       = 10 * time.Millisecond
)

// The sizes the data cases move in one request.
const (
	hotSmall  = 4 << 10
	hotMedium = 64 << 10
	hotLarge  = 1 << 20
)

// hotReadSlots is how many blocks of its size a READ case's file holds; the
// runs read them in turn.
const hotReadSlots = 4

// hotNameDigits is the width of the names CREATE and REMOVE patch in place:
// ten decimal digits name any b.N.
const (
	hotNameDigits = 10
	hotDecimal    = 10
)

// The attributes the metadata cases set: the mode files are made with and
// the one SETATTR alternates with it, and the size SETATTR alternates with
// zero.
const (
	hotFileMode  = 0o644
	hotOtherMode = 0o600
	hotDirMode   = 0o755
	hotSetSize   = 4 << 10
)

// The percentiles each case reports.
const (
	hotP50     = 50
	hotP99     = 99
	hotPercent = 100
)

// RPC's record marking and reply header (RFC 5531 sections 9 and 11), and
// the NFSv3 procedures and values the metadata cases send and read (RFC
// 1813 section 3), past those the durability rows name.
const (
	hotMarkLen      = 4
	hotLastFragment = 1 << 31
	hotRecordMax    = 1<<20 + 4<<10 // the adapter's record cap: a 1 MiB READ or WRITE and its header
	hotFirstXID     = 1 << 20       // past the XIDs the session's setup took
	msgReply        = 1             // REPLY
	msgAccepted     = 0             // MSG_ACCEPTED
	acceptSuccess   = 0             // SUCCESS
	proc3Lookup     = 3
	proc3Create     = 8
	proc3Remove     = 12
	proc3Rename     = 14
	createGuarded   = 1 // createmode3 GUARDED
	nf3Reg          = 1 // ftype3 NF3REG
	xdrTrue         = 1
	timeDontChange  = 0 // time_how DONT_CHANGE
)

// COMPOUND4args before its operations: the empty tag's length, the minor
// version and the operations' count; and SEQUENCE4args' sequenceid in a
// sequenced COMPOUND's operations, past the operation's code and the
// session ID.
const (
	compound4Head = 3 * xdrWord
	seqidAt       = xdrWord + sessionIDW
)

// hotVersions is the protocols the cases run over.
var hotVersions = []struct {
	name string
	v41  bool
}{{"3", false}, {"4.1", true}}

// hotBench is the node every case of one run times, and the files the READ
// cases share.
type hotBench struct {
	h      *nodetest.Harness
	svc    vfs.Service
	root   vfs.Handle
	addr   string
	spares int // the journal's spare target
	made   int // the names mkdir and file took
	reads  map[[2]int]hotFile
}

// hotFile is a READ case's file and what it holds.
type hotFile struct {
	fh      vfs.Handle
	content []byte
}

// hotBoxOnce prints the box once per run.
var hotBoxOnce sync.Once

// newHotBench builds and starts the node in a fresh directory under
// hotDirEnv at the scale hotScaleEnv names, serving NFS on loopback and one
// share whose root everyone may read and write, squashing nobody. It answers
// once the node is ready, has bound the share and holds its whole spare
// pool.
func newHotBench(b *testing.B) *hotBench {
	b.Helper()
	root := os.Getenv(hotDirEnv)
	if root == "" {
		b.Skipf("set %s to a directory on the device under test", hotDirEnv)
	}
	var opts []journal.Option
	spares, scale := hotFullSpares, os.Getenv(hotScaleEnv)
	switch scale {
	case "", "full":
		scale = "full"
		opts = []journal.Option{journal.WithSettings(journal.Settings{SpareTarget: hotFullSpares})}
	case "small":
		opts, spares = nodetest.SmallJournal(), nodetest.JournalSpares
	default:
		b.Fatalf("%s=%q: want small or full", hotScaleEnv, scale)
	}
	dir, err := os.MkdirTemp(root, "nfs-hotpath-")
	if err != nil {
		b.Fatalf("bench: directory under %s: %v", hotDirEnv, err)
	}
	// Registered before the node's, so it runs after the node's stop.
	b.Cleanup(func() { _ = os.RemoveAll(dir) })
	if scale == "full" {
		// The journal's mount probe takes a RAM-backed directory, where
		// fsync is free and the figures measure no device.
		if err := benchdir.Refusal(dir); err != nil {
			b.Fatalf("bench: %v", err)
		}
	}

	h := nodetest.New(b, nodetest.Device(dir, opts...))
	putSettings(b, h, adapterRows("adapters.nfs", true, 0))
	configure(b, h, storeA)
	sh := openShare(b, h, "hot")
	startedUnready(b, h)
	hb := &hotBench{h: h, svc: h.Node().Service(), root: entity.NewHandle(sh.ID, sh.Root), spares: spares, reads: map[[2]int]hotFile{}}
	api, _ := h.Node().Addrs()
	deadline := time.Now().Add(hotBackstop)
	for !hb.ready(b, sh.ID, api) {
		if time.Now().After(deadline) {
			b.Fatalf("bench: the node within %v: NFS port %d, positions %+v of %+v, %d of %d spares, %+v; want it serving the share and ready",
				hotBackstop, h.Node().NFSPort(), h.Node().Positions(), counters(b, h), hb.spareCount(), spares, get(b, api, "/health/ready"))
		}
		time.Sleep(hotPoll) // a pause between polls of the real condition
	}
	hb.addr = nfsAt(b, h).String()

	hotBoxOnce.Do(func() {
		box, err := benchdir.Describe(dir)
		if err != nil {
			b.Fatalf("bench: %v", err)
		}
		box.Print(os.Stdout)
		fmt.Printf("scale: %s\nparallel-conns: %d\n", scale, hotConns)
	})
	return hb
}

// ready reports whether the node serves NFS and the share, has reconciled
// through the records as they are now, answers ready and holds its whole
// spare pool.
func (hb *hotBench) ready(b *testing.B, share entity.ShareID, api string) bool {
	n := hb.h.Node()
	st, bound := n.Bound(share)
	return n.NFSPort() != 0 && bound && st == entity.ShareEnabled &&
		covers(n.Positions(), counters(b, hb.h)) && hb.spareCount() >= hb.spares &&
		get(b, api, "/health/ready") == (answer{http.StatusOK, "ready"})
}

// spareCount is the content spares the node's journals hold now.
func (hb *hotBench) spareCount() int {
	n := 0
	for _, j := range hb.h.Node().Engine().Stats().Journals {
		if j.Stats != nil {
			n += j.Stats.Spares
		}
	}
	return n
}

// awaitSpares waits until the journal holds its whole spare pool again.
func (hb *hotBench) awaitSpares() error {
	deadline := time.Now().Add(hotBackstop)
	for {
		have := hb.spareCount()
		if have >= hb.spares {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the journal's pool made %d of %d spares in %v", have, hb.spares, hotBackstop)
		}
		time.Sleep(hotPoll) // a pause between polls of the real condition
	}
}

// awaitIdle waits until the adapter has ended every request, so its series
// have observed each one's last stage.
func (hb *hotBench) awaitIdle(b *testing.B) {
	b.Helper()
	deadline := time.Now().Add(hotReplyBound)
	for inFlight(b, hb.h) != 0 {
		if time.Now().After(deadline) {
			b.Fatalf("bench: %v requests in flight %v after the last reply, want none", inFlight(b, hb.h), hotReplyBound)
		}
		time.Sleep(hotPoll) // a pause between polls of the real condition
	}
}

// create makes name in dir through the service, as root.
func (hb *hotBench) create(b *testing.B, dir vfs.Handle, name string, kind vfs.CreateKind, mode uint32) vfs.Handle {
	b.Helper()
	r, err := hb.svc.Create(b.Context(), rootCall(), dir, []byte(name), vfs.CreateArgs{Kind: kind, Attrs: entity.Attrs{}.WithMode(mode)})
	if err != nil {
		b.Fatalf("bench: create %s: %v", name, err)
	}
	return r.Handle
}

// mkdir makes a directory of a name no other took in the share's root.
func (hb *hotBench) mkdir(b *testing.B) vfs.Handle {
	b.Helper()
	hb.made++
	return hb.create(b, hb.root, fmt.Sprint("d", hb.made), vfs.CreateDir, hotDirMode)
}

// file makes a regular file of a name no other took in the share's root.
func (hb *hotBench) file(b *testing.B) vfs.Handle {
	b.Helper()
	hb.made++
	return hb.create(b, hb.root, fmt.Sprint("f", hb.made), vfs.CreateRegular, hotFileMode)
}

// readFile is worker w's file for the READ cases of size, made, written and
// committed through the service the first time a case asks for it.
func (hb *hotBench) readFile(b *testing.B, w, size int) hotFile {
	b.Helper()
	key := [2]int{w, size}
	if f, ok := hb.reads[key]; ok {
		return f
	}
	name := fmt.Sprintf("read-%d-%d", size, w)
	f := hotFile{fh: hb.create(b, hb.root, name, vfs.CreateRegular, hotFileMode), content: pattern(name, hotReadSlots*size)}
	ref := vfs.Anonymous(f.fh)
	for off := 0; off < len(f.content); off += size {
		hb.serviceWrite(b, ref, off, f.content[off:off+size])
	}
	if _, err := hb.svc.Commit(b.Context(), rootCall(), ref, 0, 0); err != nil {
		b.Fatalf("bench: commit %s: %v", name, err)
	}
	hb.reads[key] = f
	return f
}

// serviceWrite writes p at off through the service, waiting out a refusal
// for want of a spare.
func (hb *hotBench) serviceWrite(b *testing.B, ref vfs.OpenRef, off int, p []byte) {
	b.Helper()
	deadline := time.Now().Add(hotBackstop)
	for {
		_, err := hb.svc.Write(b.Context(), rootCall(), ref, int64(off), p, vfs.Unstable)
		var delay *vfserr.Delay
		if !errors.As(err, &delay) || delay.Cause != vfserr.DelayCapacity {
			if err != nil {
				b.Fatalf("bench: write %d bytes at %d: %v", len(p), off, err)
			}
			return
		}
		if time.Now().After(deadline) {
			b.Fatalf("bench: write %d bytes at %d retried-later for %v: %v", len(p), off, hotBackstop, err)
		}
		if err := hb.awaitSpares(); err != nil {
			b.Fatalf("bench: %v", err)
		}
		time.Sleep(hotPoll) // a pause between polls of the real condition
	}
}

// hotLayers is the node's series each case reads as a layer's time or
// count per run: a histogram of seconds, reported in nanoseconds, or a
// counter.
var hotLayers = []struct {
	unit, family string
	seconds      bool
}{
	{"nfs-ns/op", "dittofs_adapter_wire_seconds", true},
	{"engine-read-ns/op", "dittofs_engine_read_seconds", true},
	{"lock-wait-ns/op", "dittofs_engine_lock_wait_seconds", true},
	{"journal-sync-ns/op", "dittofs_journal_sync_duration_seconds", true},
	{"syncs/op", "dittofs_journal_syncs_total", false},
}

// layers reads each of hotLayers' families off the node's registry, every
// series of a family summed.
func (hb *hotBench) layers(b *testing.B) []float64 {
	b.Helper()
	mfs, err := hb.h.Metrics().Registry().Gather()
	if err != nil {
		b.Fatalf("bench: Gather: %v", err)
	}
	out := make([]float64, len(hotLayers))
	for _, mf := range mfs {
		for i, l := range hotLayers {
			if mf.GetName() != l.family {
				continue
			}
			for _, m := range mf.GetMetric() {
				if l.seconds {
					out[i] += m.GetHistogram().GetSampleSum() * float64(time.Second)
				} else {
					out[i] += m.GetCounter().GetValue()
				}
			}
		}
	}
	return out
}

// hotCase is one request, or one pair, the benchmark times.
type hotCase struct {
	name string
	size int  // the bytes a run moves, zero for a metadata case
	v41  bool // NFSv4.1's handler reaches the engine, so it runs over 4.1 too
	// prep readies connection c, worker w, for its n runs before the timer:
	// the files they touch and their requests, encoded once.
	prep func(b *testing.B, c *hotConn, w, n int) hotRun
}

// hotRun is one worker's runs: step is run i, check what runs once after
// the last, with the timer stopped.
type hotRun struct {
	step  func(i int) error
	check func() error
}

// hotCases is every case, in the order they run.
//
// decision: NFSv4.1 runs only READ, WRITE and COMMIT. Its metadata
// operations reach the same vfs.Service calls NFSv3's do, and none reaches
// the engine but SETATTR of the size, so over 4.1 they would time the
// COMPOUND's decoding again and the layers below not at all. Overturned if
// a 4.1 metadata operation gains a path of its own below the adapter.
func hotCases() []hotCase {
	var cs []hotCase
	for _, c := range []struct {
		how   stableHow
		sizes []int
	}{{unstable, []int{hotSmall, hotMedium, hotLarge}}, {fileSync, []int{hotSmall, hotMedium}}} {
		for _, size := range c.sizes {
			cs = append(cs, hotWrite(c.how, size))
		}
	}
	for _, size := range []int{hotSmall, hotMedium, hotLarge} {
		cs = append(cs, hotWriteCommit(size))
	}
	for _, size := range []int{hotSmall, hotMedium, hotLarge} {
		cs = append(cs, hotRead(size))
	}
	return append(cs, hotCreate(), hotRemove(), hotRename(), hotSetattr("mode"), hotSetattr("size"), hotGetattr(), hotLookup())
}

// sizeName names a size in a case's name.
func sizeName(size int) string {
	if size >= 1<<20 {
		return fmt.Sprintf("%dMiB", size/(1<<20))
	}
	return fmt.Sprintf("%dKiB", size/(1<<10))
}

// stableName names stable_how in a case's name.
func stableName(how stableHow) string {
	switch how {
	case unstable:
		return "UNSTABLE"
	case dataSync:
		return "DATA_SYNC"
	}
	return "FILE_SYNC"
}

// hotWrite appends size bytes a run to a file of the worker's own, as how
// asks: a fresh file each time the case runs.
func hotWrite(how stableHow, size int) hotCase {
	return hotCase{name: fmt.Sprintf("op=WRITE/stable=%s/size=%s", stableName(how), sizeName(size)), size: size, v41: true,
		prep: func(b *testing.B, c *hotConn, _, _ int) hotRun {
			q, offAt := c.writeReq(c.hb.file(b), pattern("hot-write", size), how)
			return hotRun{step: func(i int) error {
				q.put64(offAt, uint64(i)*uint64(size))
				_, err := c.write(q, size, how)
				return err
			}}
		}}
}

// hotWriteCommit appends size bytes UNSTABLE and commits them, each run: a
// client's flush of one write. Beside the pair's time it reports the
// COMMIT's own p50 and p99, whose verifier must be the WRITE's.
//
// decision: the COMMIT is timed in a pair with the WRITE it commits rather
// than alone, because a COMMIT of nothing unstable commits nothing, and
// writing between COMMITs with the timer stopped costs a StopTimer per run,
// which reads the runtime's memory statistics. The pair's ns/op less the
// UNSTABLE WRITE row's of the same size is the COMMIT's share.
func hotWriteCommit(size int) hotCase {
	return hotCase{name: fmt.Sprintf("op=WRITE+COMMIT/size=%s", sizeName(size)), size: size, v41: true,
		prep: func(b *testing.B, c *hotConn, _, n int) hotRun {
			fh := c.hb.file(b)
			q, offAt := c.writeReq(fh, pattern("hot-write", size), unstable)
			cq := c.commitReq(fh)
			c.split = make([]time.Duration, 0, n)
			return hotRun{step: func(i int) error {
				q.put64(offAt, uint64(i)*uint64(size))
				wv, err := c.write(q, size, unstable)
				if err != nil {
					return err
				}
				t, waited := time.Now(), c.waited
				cv, err := c.commit(cq)
				if err != nil {
					return err
				}
				c.split = append(c.split, time.Since(t)-(c.waited-waited))
				if cv != wv {
					return fmt.Errorf("COMMIT answered verifier %x, want the WRITE's %x", cv, wv)
				}
				return nil
			}}
		}}
}

// hotRead reads size bytes a run from the worker's READ file of size, its
// blocks in turn: each reply's length and eof are checked as it comes, and
// the last reply's bytes against what the file holds once the runs end.
//
// decision: only the last reply's bytes are compared, after the timer
// stops, since a compare of every reply would add a memory pass per run to
// the figure. A server that answers the right length with wrong bytes on
// some runs and not the last goes unseen here; the durability rows catch
// it.
func hotRead(size int) hotCase {
	return hotCase{name: fmt.Sprintf("op=READ/size=%s", sizeName(size)), size: size, v41: true,
		prep: func(b *testing.B, c *hotConn, w, _ int) hotRun {
			f := c.hb.readFile(b, w, size)
			q, offAt := c.readReq(f.fh, size)
			var last []byte
			lastOff := -1
			return hotRun{
				step: func(i int) error {
					off := (i % hotReadSlots) * size
					q.put64(offAt, uint64(off))
					eof, data, err := c.read(q)
					if err != nil {
						return err
					}
					if len(data) != size {
						return fmt.Errorf("READ of %d bytes at %d answered %d", size, off, len(data))
					}
					if want := off+size == len(f.content); eof != want {
						return fmt.Errorf("READ of %d bytes at %d of %d answered eof %v, want %v", size, off, len(f.content), eof, want)
					}
					last, lastOff = data, off
					return nil
				},
				check: func() error {
					if lastOff >= 0 && !bytes.Equal(last, f.content[lastOff:lastOff+size]) {
						return fmt.Errorf("READ of %d bytes at %d answered bytes other than those written", size, lastOff)
					}
					return nil
				},
			}
		}}
}

// hotCreate creates a file a run, GUARDED, under a fresh name in a
// directory of the worker's own.
func hotCreate() hotCase {
	return hotCase{name: "op=CREATE", prep: func(b *testing.B, c *hotConn, _, _ int) hotRun {
		var w nfswire.Writer
		w.Opaque(c.hb.mkdir(b))
		nameAt := len(w.Bytes()) + xdrWord
		w.String(hotName(0))
		w.Uint32(createGuarded)
		sattrMode(&w, hotFileMode)
		q := v3Req(proc3Create, w.Bytes())
		return hotRun{step: func(i int) error {
			q.name(nameAt, i)
			st, r, err := c.send(q)
			if err := okStatus("CREATE", st, err); err != nil {
				return err
			}
			// CREATE3resok: post_op_fh3 first.
			if follows, err := r.Uint32(); err != nil || follows != xdrTrue {
				return fmt.Errorf("CREATE answered no handle: follows %d, %v", follows, err)
			}
			return nil
		}}
	}}
}

// hotRemove removes a file a run from a directory of the worker's own,
// whose files the service made before the timer.
//
// decision: the files are made untimed, one service Create per run, which
// Go does not count when it sizes b.N. A Create through the service costs
// less than the REMOVE it readies, which syncs the journal besides, so the
// case's wall time stays under twice its timed loop. Pair it with a timed CREATE
// instead if a host ever shows the Create costing more.
func hotRemove() hotCase {
	return hotCase{name: "op=REMOVE", prep: func(b *testing.B, c *hotConn, _, n int) hotRun {
		dir := c.hb.mkdir(b)
		for i := range n {
			c.hb.create(b, dir, hotName(i), vfs.CreateRegular, hotFileMode)
		}
		var w nfswire.Writer
		w.Opaque(dir)
		nameAt := len(w.Bytes()) + xdrWord
		w.String(hotName(0))
		q := v3Req(proc3Remove, w.Bytes())
		return hotRun{step: func(i int) error {
			q.name(nameAt, i)
			st, _, err := c.send(q)
			return okStatus("REMOVE", st, err)
		}}
	}}
}

// hotRename renames a file of the worker's own from a to b and back, a run
// each.
func hotRename() hotCase {
	return hotCase{name: "op=RENAME", prep: func(b *testing.B, c *hotConn, _, _ int) hotRun {
		dir := c.hb.mkdir(b)
		c.hb.create(b, dir, "a", vfs.CreateRegular, hotFileMode)
		var qs [2]*hotReq
		for i, names := range [2][2]string{{"a", "b"}, {"b", "a"}} {
			var w nfswire.Writer
			w.Opaque(dir)
			w.String(names[0])
			w.Opaque(dir)
			w.String(names[1])
			qs[i] = v3Req(proc3Rename, w.Bytes())
		}
		return hotRun{step: func(i int) error {
			st, _, err := c.send(qs[i%len(qs)])
			return okStatus("RENAME", st, err)
		}}
	}}
}

// hotSetattr sets a file's mode, or its size, a run, unguarded, alternating
// between two values so every run changes it.
func hotSetattr(attr string) hotCase {
	return hotCase{name: "op=SETATTR/attr=" + attr, prep: func(b *testing.B, c *hotConn, _, _ int) hotRun {
		// SETATTR3args: object, new_attributes, guard.
		var w nfswire.Writer
		w.Opaque(c.hb.file(b))
		var at int
		if attr == "mode" {
			at = sattrMode(&w, hotOtherMode)
		} else {
			at = sattrSize(&w, hotSetSize)
		}
		w.Uint32(0) // sattrguard3: no check
		q := v3Req(procSetattr, w.Bytes())
		modes, sizes := [2]uint32{hotOtherMode, hotFileMode}, [2]uint64{hotSetSize, 0}
		return hotRun{step: func(i int) error {
			if attr == "mode" {
				q.put32(at, modes[i%len(modes)])
			} else {
				q.put64(at, sizes[i%len(sizes)])
			}
			st, _, err := c.send(q)
			return okStatus("SETATTR", st, err)
		}}
	}}
}

// hotGetattr reads a file's attributes a run.
func hotGetattr() hotCase {
	return hotCase{name: "op=GETATTR", prep: func(b *testing.B, c *hotConn, _, _ int) hotRun {
		var w nfswire.Writer
		w.Opaque(c.hb.file(b))
		q := v3Req(procGetattr, w.Bytes())
		return hotRun{step: func(int) error {
			st, r, err := c.send(q)
			if err := okStatus("GETATTR", st, err); err != nil {
				return err
			}
			if typ, err := r.Uint32(); err != nil || typ != nf3Reg {
				return fmt.Errorf("GETATTR answered type %d, %v; want NF3REG", typ, err)
			}
			return nil
		}}
	}}
}

// hotLookup looks a file of the worker's own up in its directory a run.
func hotLookup() hotCase {
	return hotCase{name: "op=LOOKUP", prep: func(b *testing.B, c *hotConn, _, _ int) hotRun {
		dir := c.hb.mkdir(b)
		c.hb.create(b, dir, "l", vfs.CreateRegular, hotFileMode)
		var w nfswire.Writer
		w.Opaque(dir)
		w.String("l")
		q := v3Req(proc3Lookup, w.Bytes())
		return hotRun{step: func(int) error {
			st, r, err := c.send(q)
			if err := okStatus("LOOKUP", st, err); err != nil {
				return err
			}
			if fh, err := r.Opaque(); err != nil || len(fh) == 0 {
				return fmt.Errorf("LOOKUP answered handle %x, %v; want one", fh, err)
			}
			return nil
		}}
	}}
}

// sattrMode writes a sattr3 setting the mode alone and answers where the
// mode lies in w.
func sattrMode(w *nfswire.Writer, mode uint32) int {
	w.Uint32(xdrTrue)
	at := len(w.Bytes())
	w.Uint32(mode)
	w.Uint32(0) // uid unset
	w.Uint32(0) // gid unset
	w.Uint32(0) // size unset
	w.Uint32(timeDontChange)
	w.Uint32(timeDontChange)
	return at
}

// sattrSize writes a sattr3 setting the size alone and answers where the
// size lies in w.
func sattrSize(w *nfswire.Writer, size uint64) int {
	w.Uint32(0) // mode unset
	w.Uint32(0) // uid unset
	w.Uint32(0) // gid unset
	w.Uint32(xdrTrue)
	at := len(w.Bytes())
	w.Uint64(size)
	w.Uint32(timeDontChange)
	w.Uint32(timeDontChange)
	return at
}

// hotName is run i's name in CREATE and REMOVE, hotNameDigits wide.
func hotName(i int) string { return fmt.Sprintf("%0*d", hotNameDigits, i) }

// okStatus is nil for a reply of OK, else the error naming op.
func okStatus(op string, st uint32, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if st != nfsOK {
		return fmt.Errorf("%s answered %s, want OK", op, statusName(st))
	}
	return nil
}

// run times case c over the protocol v41 names, serial or parallel: the
// workers' connections and files are readied, the spare pool waited for and
// the node's series read before the timer starts.
func (hb *hotBench) run(b *testing.B, v41, serial bool, c hotCase) {
	k := 1
	if !serial {
		k = min(hotConns, b.N)
	}
	conns := make([]*hotConn, k)
	runs := make([]hotRun, k)
	for w := range k {
		n := b.N/k + btoi(w < b.N%k)
		conns[w] = hb.dial(b, v41, serial, n)
		runs[w] = c.prep(b, conns[w], w, n)
	}
	defer func() {
		for _, conn := range conns {
			_ = conn.nc.Close()
		}
	}()
	if err := hb.awaitSpares(); err != nil {
		b.Fatalf("bench: %v", err)
	}
	hb.awaitIdle(b)
	before := hb.layers(b)
	hb.h.Updates() // counts the store's transactions from here
	if c.size > 0 {
		b.SetBytes(int64(c.size))
	}
	b.ReportAllocs()
	b.ResetTimer()

	errs := make([]error, k)
	if serial {
		errs[0] = conns[0].loop(runs[0])
	} else {
		var wg sync.WaitGroup
		for w := range k {
			wg.Go(func() { errs[w] = conns[w].loop(runs[w]) })
		}
		wg.Wait()
	}
	b.StopTimer()

	if err := errors.Join(errs...); err != nil {
		b.Fatalf("%s: %v", c.name, err)
	}
	for _, r := range runs {
		if r.check != nil {
			if err := r.check(); err != nil {
				b.Fatalf("%s: %v", c.name, err)
			}
		}
	}
	hb.awaitIdle(b)
	after, txns := hb.layers(b), hb.h.Updates()
	var lat, split []time.Duration
	retries := 0
	for _, conn := range conns {
		lat, split = append(lat, conn.lat...), append(split, conn.split...)
		retries += conn.retries
	}
	reportPercentiles(b, lat, "")
	reportPercentiles(b, split, "commit-")
	for i, l := range hotLayers {
		b.ReportMetric((after[i]-before[i])/float64(b.N), l.unit)
	}
	b.ReportMetric(float64(txns)/float64(b.N), "store-txns/op")
	b.ReportMetric(float64(retries)/float64(b.N), "retries/op")
}

// btoi is 1 for true.
func btoi(v bool) int {
	if v {
		return 1
	}
	return 0
}

// reportPercentiles reports lat's p50 and p99 under prefix, nothing for no
// latencies.
func reportPercentiles(b *testing.B, lat []time.Duration, prefix string) {
	if len(lat) == 0 {
		return
	}
	slices.Sort(lat)
	for _, p := range []int{hotP50, hotP99} {
		b.ReportMetric(float64(lat[min(len(lat)-1, len(lat)*p/hotPercent)].Nanoseconds()), fmt.Sprintf("%sp%d-ns", prefix, p))
	}
}

// hotConn is one connection's client end: requests encoded once and
// rewritten in place, and one buffer every reply is read into, so a run
// allocates little on the client's side. Over NFSv4.1 it holds a session of
// its own, opened before the timer.
type hotConn struct {
	hb      *hotBench
	b       *testing.B
	nc      net.Conn
	v4      *v41Client // the session, nil over NFSv3
	pause   bool       // serial: a wait for spares stops the timer
	n       int        // the runs it makes
	xid     uint32
	mark    [hotMarkLen]byte
	buf     []byte
	lat     []time.Duration // each run's time, less its waits for spares
	split   []time.Duration // a pair's second request's own time
	retries int             // the requests answered retry-later and sent again
	waited  time.Duration   // the time spent waiting for spares
}

// dial opens a connection to the node's NFS port, with a session over
// NFSv4.1, for n runs.
func (hb *hotBench) dial(b *testing.B, v41, serial bool, n int) *hotConn {
	b.Helper()
	nc, err := net.Dial("tcp", hb.addr)
	if err != nil {
		b.Fatalf("bench: dial the node's NFS port: %v", err)
	}
	c := &hotConn{hb: hb, b: b, nc: nc, pause: serial, n: n, xid: hotFirstXID, buf: make([]byte, hotRecordMax), lat: make([]time.Duration, 0, n)}
	if v41 {
		c.v4 = openV41(b, nfsclient.Over(nc), durRoot, "hotpath")
	}
	return c
}

// loop runs r's steps, each timed.
func (c *hotConn) loop(r hotRun) error {
	for i := range c.n {
		t, waited := time.Now(), c.waited
		if err := r.step(i); err != nil {
			return fmt.Errorf("run %d: %w", i, err)
		}
		c.lat = append(c.lat, time.Since(t)-(c.waited-waited))
	}
	return nil
}

// hotReq is one request encoded once behind its record mark. send rewrites
// its XID and, over NFSv4.1, SEQUENCE's seqid; a case rewrites the fields
// it marked by their offsets in the arguments.
type hotReq struct {
	rec  []byte
	args int    // where the arguments start in rec
	last uint32 // the COMPOUND's last operation; zero over NFSv3
}

func (q *hotReq) put32(at int, v uint32) { binary.BigEndian.PutUint32(q.rec[q.args+at:], v) }
func (q *hotReq) put64(at int, v uint64) { binary.BigEndian.PutUint64(q.rec[q.args+at:], v) }

// name writes hotName(i) over the name at at, in place.
func (q *hotReq) name(at, i int) {
	d := q.rec[q.args+at : q.args+at+hotNameDigits]
	for j := len(d) - 1; j >= 0; j-- {
		d[j] = '0' + byte(i%hotDecimal)
		i /= hotDecimal
	}
}

// encode is a call of proc with args behind its record mark.
func encode(vers, proc uint32, args []byte, last uint32) *hotReq {
	call := nfsclient.Encode(0, nfsclient.Call{Prog: progNFS, Vers: vers, Proc: proc, Cred: durRoot, Args: args})
	rec := binary.BigEndian.AppendUint32(make([]byte, 0, hotMarkLen+len(call)), hotLastFragment|uint32(len(call)))
	rec = append(rec, call...)
	return &hotReq{rec: rec, args: len(rec) - len(args), last: last}
}

// v3Req is NFSv3's proc with args.
func v3Req(proc uint32, args []byte) *hotReq { return encode(3, proc, args, 0) }

// v4Req is a COMPOUND of o, whose last operation is last.
func v4Req(o *ops, last uint32) *hotReq {
	return encode(nfsV4, procCompound, compoundArgs(o), last)
}

// writeReq is a WRITE of p to fh as how asks, and where its offset lies in
// the arguments.
func (c *hotConn) writeReq(fh, p []byte, how stableHow) (*hotReq, int) {
	if c.v4 == nil {
		// WRITE3args: file, offset, count, stable, data.
		var w nfswire.Writer
		w.Opaque(fh)
		at := len(w.Bytes())
		w.Uint64(0)
		w.Uint32(uint32(len(p)))
		w.Uint32(uint32(how))
		w.Opaque(p)
		return v3Req(proc3Write, w.Bytes()), at
	}
	// WRITE4args: stateid, offset, stable, data.
	o := c.v4.onFile(fh)
	w := o.op(op4Write)
	anonymous(w)
	at := compound4Head + len(w.Bytes())
	w.Uint64(0)
	w.Uint32(uint32(how))
	w.Opaque(p)
	return v4Req(&o, op4Write), at
}

// commitReq is a COMMIT of the whole of fh.
func (c *hotConn) commitReq(fh []byte) *hotReq {
	if c.v4 == nil {
		// COMMIT3args: file, offset, count; a count of 0 commits to the end.
		var w nfswire.Writer
		w.Opaque(fh)
		w.Uint64(0)
		w.Uint32(0)
		return v3Req(proc3Commit, w.Bytes())
	}
	o := c.v4.onFile(fh)
	w := o.op(op4Commit)
	w.Uint64(0)
	w.Uint32(0)
	return v4Req(&o, op4Commit)
}

// readReq is a READ of size bytes of fh, and where its offset lies in the
// arguments.
func (c *hotConn) readReq(fh []byte, size int) (*hotReq, int) {
	if c.v4 == nil {
		// READ3args: file, offset, count.
		var w nfswire.Writer
		w.Opaque(fh)
		at := len(w.Bytes())
		w.Uint64(0)
		w.Uint32(uint32(size))
		return v3Req(proc3Read, w.Bytes()), at
	}
	// READ4args: stateid, offset, count.
	o := c.v4.onFile(fh)
	w := o.op(op4Read)
	anonymous(w)
	at := compound4Head + len(w.Bytes())
	w.Uint64(0)
	w.Uint32(uint32(size))
	return v4Req(&o, op4Read), at
}

// write sends q, a WRITE of size bytes as how asks, and fails unless it is
// answered OK with a count of size and at least how's stability; it
// answers the verifier.
func (c *hotConn) write(q *hotReq, size int, how stableHow) (writeVerf, error) {
	st, r, err := c.send(q)
	if err := okStatus("WRITE", st, err); err != nil {
		return writeVerf{}, err
	}
	if c.v4 == nil {
		if err := skipWCC(r); err != nil {
			return writeVerf{}, err
		}
	}
	// WRITE3resok past its wcc_data, and WRITE4resok: count, committed,
	// verifier.
	count, err := r.Uint32()
	if err != nil {
		return writeVerf{}, err
	}
	committed, err := r.Uint32()
	if err != nil {
		return writeVerf{}, err
	}
	if count != uint32(size) {
		return writeVerf{}, fmt.Errorf("WRITE of %d bytes answered count %d", size, count)
	}
	if stableHow(committed) < how {
		return writeVerf{}, fmt.Errorf("WRITE as %s answered committed %s", stableName(how), stableName(stableHow(committed)))
	}
	_, v, err := verfOf(st, r)
	return v, err
}

// commit sends q, a COMMIT, and answers its verifier.
func (c *hotConn) commit(q *hotReq) (writeVerf, error) {
	st, r, err := c.send(q)
	if err := okStatus("COMMIT", st, err); err != nil {
		return writeVerf{}, err
	}
	if c.v4 == nil {
		if err := skipWCC(r); err != nil {
			return writeVerf{}, err
		}
	}
	_, v, err := verfOf(st, r)
	return v, err
}

// read sends q, a READ, and answers its eof and data, which alias the
// connection's buffer until the next reply.
func (c *hotConn) read(q *hotReq) (bool, []byte, error) {
	st, r, err := c.send(q)
	if err := okStatus("READ", st, err); err != nil {
		return false, nil, err
	}
	count := -1
	if c.v4 == nil {
		// READ3resok: file_attributes, count, eof, data.
		if err := skipOptional(r, fattr3W); err != nil {
			return false, nil, err
		}
		n, err := r.Uint32()
		if err != nil {
			return false, nil, err
		}
		count = int(n)
	}
	// READ4resok, and READ3resok past its count: eof, data.
	eof, err := r.Uint32()
	if err != nil {
		return false, nil, err
	}
	data, err := r.Opaque()
	if err != nil {
		return false, nil, err
	}
	if count >= 0 && count != len(data) {
		return false, nil, fmt.Errorf("READ answered count %d beside %d bytes", count, len(data))
	}
	return eof != 0, data, nil
}

// send sends q and answers its status and a reader at its result: NFSv3's
// past the status, the COMPOUND's last operation's past its status.
//
// decision: a request answered retry-later (JUKEBOX, DELAY) waits for the
// journal's whole spare pool and is sent again, each counted in retries/op:
// a journal refuses a write while it has no spare for the next segment, and
// a client retries it. Serial, the wait stops the timer and leaves the run's
// latency; parallel, the timer runs on, since it is the benchmark's alone,
// and the figure carries the wait. A case whose retries/op is not zero
// measured the pool as well as the path.
func (c *hotConn) send(q *hotReq) (uint32, *nfswire.Reader, error) {
	var deadline time.Time
	for {
		st, r, err := c.roundTrip(q)
		if err != nil || st != nfsJukebox {
			return st, r, err
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(hotBackstop)
		} else if time.Now().After(deadline) {
			return st, nil, fmt.Errorf("answered %s for %v", statusName(st), hotBackstop)
		}
		c.retries++
		t := time.Now()
		if c.pause {
			c.b.StopTimer()
		}
		err = c.hb.awaitSpares()
		if c.pause {
			c.b.StartTimer()
		}
		c.waited += time.Since(t)
		if err != nil {
			return st, nil, err
		}
	}
}

// roundTrip sends q under the next XID, and seqid over NFSv4.1, and reads
// its reply.
func (c *hotConn) roundTrip(q *hotReq) (uint32, *nfswire.Reader, error) {
	c.xid++
	binary.BigEndian.PutUint32(q.rec[hotMarkLen:], c.xid)
	if c.v4 != nil {
		binary.BigEndian.PutUint32(q.rec[q.args+compound4Head+seqidAt:], c.v4.seq+1)
	}
	if _, err := c.nc.Write(q.rec); err != nil {
		return 0, nil, err
	}
	body, err := c.reply()
	if err != nil {
		return 0, nil, err
	}
	if c.v4 == nil {
		r := nfswire.NewReader(body)
		st, err := r.Uint32()
		return st, r, err
	}
	st, r, err := compoundReply(body)
	if err != nil {
		return 0, nil, err
	}
	return c.v4.results(st, r, q.last)
}

// reply reads the reply to c.xid into the connection's buffer, its
// fragments joined, and answers its results: accepted, with SUCCESS, or an
// error.
func (c *hotConn) reply() ([]byte, error) {
	if err := c.nc.SetReadDeadline(time.Now().Add(hotReplyBound)); err != nil {
		return nil, err
	}
	n := 0
	for {
		if _, err := io.ReadFull(c.nc, c.mark[:]); err != nil {
			return nil, err
		}
		m := binary.BigEndian.Uint32(c.mark[:])
		size := int(m &^ hotLastFragment)
		if n+size > len(c.buf) {
			return nil, fmt.Errorf("a reply of more than %d bytes", len(c.buf))
		}
		if _, err := io.ReadFull(c.nc, c.buf[n:n+size]); err != nil {
			return nil, err
		}
		n += size
		if m&hotLastFragment != 0 {
			break
		}
	}
	return replyBody(c.buf[:n], c.xid)
}

// replyBody is the results of rec, a reply to xid accepted with SUCCESS
// (RFC 5531 section 9), read in place.
func replyBody(rec []byte, xid uint32) ([]byte, error) {
	const (
		typeAt     = xdrWord
		statAt     = typeAt + xdrWord
		verfAt     = statAt + xdrWord + xdrWord // past the verifier's flavour
		verfBodyAt = verfAt + xdrWord
	)
	if len(rec) < verfBodyAt {
		return nil, fmt.Errorf("a reply of %d bytes, shorter than its header", len(rec))
	}
	if got := binary.BigEndian.Uint32(rec); got != xid {
		return nil, fmt.Errorf("a reply to XID %d, want %d", got, xid)
	}
	if binary.BigEndian.Uint32(rec[typeAt:]) != msgReply || binary.BigEndian.Uint32(rec[statAt:]) != msgAccepted {
		return nil, fmt.Errorf("a reply not accepted: %x", rec[:verfBodyAt])
	}
	at := verfBodyAt + (int(binary.BigEndian.Uint32(rec[verfAt:]))+xdrWord-1)&^(xdrWord-1)
	if len(rec) < at+xdrWord {
		return nil, fmt.Errorf("a reply of %d bytes, shorter than its accept_stat", len(rec))
	}
	if st := binary.BigEndian.Uint32(rec[at:]); st != acceptSuccess {
		return nil, fmt.Errorf("accept_stat %d, want SUCCESS", st)
	}
	return rec[at+xdrWord:], nil
}
