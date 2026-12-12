//go:build vfs_load

package integration

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/benchdir"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// loadDirEnv names a directory on the device under test. Without it the
// benchmarks skip, and the suite's own guard fails the cell.
const loadDirEnv = "DITTOFS_BENCH_DIR"

// loadScaleEnv picks the composition's journal: unset or "full" is the
// journal's defaults behind its mount probe, as production opens it, and the
// only scale whose figures mean something; "small" is the hosted runner's,
// which checks that every benchmark still runs.
const loadScaleEnv = "DITTOFS_STRESS_SCALE"

// journalDefaultStreams is the journal's default append streams, and so its
// default spare target, which the full scale waits for before it answers.
const journalDefaultStreams = 16

// loadScale is the composition the scale names, and the scale's name.
func loadScale(b *testing.B) (nodeParams, string) {
	b.Helper()
	switch s := os.Getenv(loadScaleEnv); s {
	case "", "full":
		return nodeParams{journal: journal.Settings{SpareTarget: journalDefaultStreams}, clients: 1}, "full"
	case "small":
		return smallNode(1), s
	default:
		b.Fatalf("%s=%q: want small or full", loadScaleEnv, s)
		return nodeParams{}, ""
	}
}

// loadBase is a fresh directory under loadDirEnv, removed when the benchmark
// ends; the benchmark skips when loadDirEnv is unset.
func loadBase(b *testing.B) string {
	b.Helper()
	root := os.Getenv(loadDirEnv)
	if root == "" {
		b.Skipf("set %s to a directory on the device under test", loadDirEnv)
	}
	dir, err := os.MkdirTemp(root, "vfs-bench-")
	if err != nil {
		b.Fatalf("bench: directory under %s: %v", loadDirEnv, err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// loadBoxOnce prints the box once per run.
var loadBoxOnce sync.Once

// printLoadBox prints, before the first result line, what every result of
// the run is recorded with, as key: value lines benchstat reads as their
// configuration: the box from benchdir, the scale, and the concurrency of
// each row.
func printLoadBox(b *testing.B, dir, scale string, concurrency int) {
	b.Helper()
	loadBoxOnce.Do(func() {
		box, err := benchdir.Describe(dir)
		if err != nil {
			b.Fatalf("bench: %v", err)
		}
		box.Print(os.Stdout)
		fmt.Printf("scale: %s\nconcurrency: %d\n", scale, concurrency)
	})
}

// The sizes BenchmarkOps reads and writes in one call.
const (
	opsSmall = 4 << 10
	opsLarge = 1 << 20
)

// opsListed is how many files the listed directory holds: fewer than one
// page of vfsPageEntries, so a ReadDir of one page lists them all.
const opsListed = 128

// opsFile is a file BenchmarkOps made, by its handle and its ID.
type opsFile struct {
	h  vfs.Handle
	id entity.FileID
}

// opsFixture is the composition BenchmarkOps times and the files it made in
// the share's root before any timer started.
type opsFixture struct {
	nc    *nodeComposition
	svc   vfs.Service
	call  vfs.Call // the client, NFSv3-shaped
	opens vfs.Call // the same user as an SMB client, which opens
	root  vfs.Handle
	files map[string]opsFile
	// spares is the journal's spare target, which a write refused for want
	// of a spare waits for.
	spares int
}

// opsContent is the content of a file read, size bytes of pattern seed: no
// run of zeros, so a read that leaves the buffer as it was shows.
func opsContent(size int, seed byte) []byte {
	p := make([]byte, size)
	for i := range p {
		p[i] = byte(i) ^ seed | 1
	}
	return p
}

// The seeds of what the files read hold and what the writes write.
const (
	opsReadSeed  = 0x5a
	opsWriteSeed = 0xc3
)

// composeOps builds the composition under the bench directory, at the
// scale loadScaleEnv names, and makes every file BenchmarkOps reads, writes,
// looks up, opens and lists, all through the service as the client.
func composeOps(b *testing.B) *opsFixture {
	b.Helper()
	// Registered first, so its checks run after the composition's stop.
	prof.Watch(b, prof.Options{})
	base := loadBase(b)
	p, scale := loadScale(b)
	if scale == "full" {
		// The journal's mount probe takes a RAM-backed directory, where
		// fsync is free and the figures measure no device.
		if err := benchdir.Refusal(base); err != nil {
			b.Fatalf("bench: %v", err)
		}
	}
	nc := composeNode(b, base, p)
	ctx := b.Context()
	f := &opsFixture{nc: nc, svc: nc.fs.Timed(), call: nc.clients[0], files: map[string]opsFile{}, spares: p.journal.SpareTarget}

	root, _, err := f.svc.Root(ctx, f.call, vfs.ShareRef{Path: nc.store.Share.Path})
	if err != nil {
		b.Fatalf("bench: the share's root: %v", err)
	}
	f.root = root

	for _, size := range []int{opsSmall, opsLarge} {
		name := opsName("read", size)
		h := f.create(b, root, name, vfs.CreateRegular)
		ref := vfs.Anonymous(h.h)
		// A write the journal finds no spare segment for is answered retry
		// shortly, so the setup waits for the spare pool as each timed leg does.
		if err := nc.awaitSpares(ctx, f.spares); err != nil {
			b.Fatalf("bench: the journal's spares before writing %s: %v", name, err)
		}
		if _, err := f.svc.Write(ctx, f.call, ref, 0, opsContent(size, opsReadSeed), vfs.Unstable); err != nil {
			b.Fatalf("bench: write %s: %v", name, err)
		}
		if _, err := f.svc.Commit(ctx, f.call, ref, 0, 0); err != nil {
			b.Fatalf("bench: commit %s: %v", name, err)
		}
		// The size reaches the store's record, so the store's own GetAttr
		// answers what the service's does.
		if err := nc.e.CommitExistence(ctx, nc.share.ID, h.id); err != nil {
			b.Fatalf("bench: commit %s's existence: %v", name, err)
		}
		for _, via := range []string{"service", "direct"} {
			f.create(b, root, opsName("write-"+via, size), vfs.CreateRegular)
		}
	}
	list := f.create(b, root, "list", vfs.CreateDir)
	for i := range opsListed {
		f.create(b, list.h, fmt.Sprintf("e%03d", i), vfs.CreateRegular)
	}

	cl := openstate.Client{ClientRecord: entity.ClientRecord{Protocol: entity.ProtocolSMB, Name: []byte("vfs-bench"), Boot: [8]byte{1}, Recovery: entity.RecoverReconnect}}
	pr, err := nc.opens.Clients().Propose(ctx, cl, nodeClient)
	if err != nil {
		b.Fatalf("bench: the SMB client: %v", err)
	}
	id, _, err := nc.opens.Clients().Connect(ctx, cl, &pr)
	if err != nil {
		b.Fatalf("bench: the SMB client: %v", err)
	}
	f.opens = f.call
	f.opens.Caps, f.opens.Client = vfs.SMBCaps, id

	printLoadBox(b, base, scale, 1)
	return f
}

// opsName names the file of role and size.
func opsName(role string, size int) string {
	return fmt.Sprintf("%s-%d", role, size)
}

// opsSizeName is size as a sub-benchmark's name gives it.
func opsSizeName(size int) string {
	if size >= 1<<20 {
		return fmt.Sprintf("%dMiB", size>>20)
	}
	return fmt.Sprintf("%dKiB", size>>10)
}

// create makes name in dir as the client and keeps it under name.
func (f *opsFixture) create(b *testing.B, dir vfs.Handle, name string, kind vfs.CreateKind) opsFile {
	b.Helper()
	mode := uint32(vfsFileMode)
	if kind == vfs.CreateDir {
		mode = vfsDirMode
	}
	res, err := f.svc.Create(b.Context(), f.call, dir, []byte(name), vfs.CreateArgs{Kind: kind, Attrs: vfs.Attrs{}.WithMode(mode)})
	if err != nil {
		b.Fatalf("bench: create %s: %v", name, err)
	}
	o := opsFile{h: res.Handle, id: res.File.ID}
	f.files[name] = o
	return o
}

// BenchmarkOps times one call of each operation of RFC 17 §8's
// per-operation row through the service, over the composition the node
// builds, on the device under test; and, for each operation with one, the
// store's or the engine's own call doing the same work, so
// benchstat -col /via gives the service's overhead. Every call's answer is
// checked, so no figure times an error or a short read.
func BenchmarkOps(b *testing.B) {
	f := composeOps(b)
	ctx := b.Context()
	share := f.nc.share.ID
	ns, files := f.nc.store.Store.Namespace(), f.nc.store.Store.Files()
	admin := f.nc.store.Admin

	b.Run("op=GetAttr/via=service", func(b *testing.B) {
		want := f.files[opsName("read", opsSmall)]
		b.ReportAllocs()
		for b.Loop() {
			got, err := f.svc.GetAttr(ctx, f.call, want.h)
			if err != nil || got.ID != want.id || got.Size != opsSmall {
				b.Fatalf("GetAttr: file %v of size %d, %v; want file %v of size %d", got.ID, got.Size, err, want.id, opsSmall)
			}
		}
	})
	b.Run("op=GetAttr/via=direct", func(b *testing.B) {
		want := f.files[opsName("read", opsSmall)]
		b.ReportAllocs()
		for b.Loop() {
			got, err := files.Get(ctx, admin, want.h)
			if err != nil || got.ID != want.id || got.Size != opsSmall {
				b.Fatalf("Files.Get: file %v of size %d, %v; want file %v of size %d", got.ID, got.Size, err, want.id, opsSmall)
			}
		}
	})

	lookup := opsName("read", opsSmall)
	b.Run("op=Lookup/via=service", func(b *testing.B) {
		want, name := f.files[lookup], []byte(lookup)
		b.ReportAllocs()
		for b.Loop() {
			_, got, err := f.svc.Lookup(ctx, f.call, f.root, name)
			if err != nil || got.ID != want.id {
				b.Fatalf("Lookup %s: file %v, %v; want file %v", lookup, got.ID, err, want.id)
			}
		}
	})
	b.Run("op=Lookup/via=direct", func(b *testing.B) {
		want, name := f.files[lookup], []byte(lookup)
		b.ReportAllocs()
		for b.Loop() {
			_, got, err := ns.Lookup(ctx, admin, f.root, name)
			if err != nil || got.ID != want.id {
				b.Fatalf("Namespace.Lookup %s: file %v, %v; want file %v", lookup, got.ID, err, want.id)
			}
		}
	})

	for _, size := range []int{opsSmall, opsLarge} {
		file := f.files[opsName("read", size)]
		want := opsContent(size, opsReadSeed)
		b.Run(fmt.Sprintf("op=Read/size=%s/via=service", opsSizeName(size)), func(b *testing.B) {
			buf, ref := make([]byte, size), vfs.Anonymous(file.h)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				rd, err := f.svc.Read(ctx, f.call, ref, 0, buf)
				n := rd.N
				if err != nil || n != size {
					b.Fatalf("Read: %d bytes, %v; want %d", n, err, size)
				}
			}
			if !bytes.Equal(buf, want) {
				b.Fatalf("Read: the bytes read differ from the file's %d", size)
			}
		})
		b.Run(fmt.Sprintf("op=Read/size=%s/via=direct", opsSizeName(size)), func(b *testing.B) {
			buf := make([]byte, size)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				n, err := f.nc.e.Read(ctx, share, file.id, 0, buf)
				if err != nil || n != size {
					b.Fatalf("Engine.Read: %d bytes, %v; want %d", n, err, size)
				}
			}
			if !bytes.Equal(buf, want) {
				b.Fatalf("Engine.Read: the bytes read differ from the file's %d", size)
			}
		})
	}

	for _, size := range []int{opsSmall, opsLarge} {
		payload := opsContent(size, opsWriteSeed)
		b.Run(fmt.Sprintf("op=Write/size=%s/via=service", opsSizeName(size)), func(b *testing.B) {
			file := f.files[opsName("write-service", size)]
			ref := vfs.Anonymous(file.h)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			waits := 0
			for b.Loop() {
				res, err := f.svc.Write(ctx, f.call, ref, 0, payload, vfs.Unstable)
				for f.awaitSpare(b, err) {
					waits++
					res, err = f.svc.Write(ctx, f.call, ref, 0, payload, vfs.Unstable)
				}
				if err != nil || res.N != size {
					b.Fatalf("Write: %d bytes, %v; want %d", res.N, err, size)
				}
			}
			b.ReportMetric(float64(waits)/float64(b.N), "spare-waits/op")
			f.readBack(b, file, payload)
		})
		b.Run(fmt.Sprintf("op=Write/size=%s/via=direct", opsSizeName(size)), func(b *testing.B) {
			file := f.files[opsName("write-direct", size)]
			b.SetBytes(int64(size))
			b.ReportAllocs()
			waits := 0
			for b.Loop() {
				_, err := f.nc.e.Write(ctx, share, file.id, 0, payload, engine.WriteOpts{})
				for f.awaitSpare(b, err) {
					waits++
					_, err = f.nc.e.Write(ctx, share, file.id, 0, payload, engine.WriteOpts{})
				}
				if err != nil {
					b.Fatalf("Engine.Write: %v", err)
				}
			}
			b.ReportMetric(float64(waits)/float64(b.N), "spare-waits/op")
			f.readBack(b, file, payload)
		})
	}

	// No direct counterpart: an open's work is the service's own, open
	// state's steps under its admission and its grant.
	b.Run("op=Open/via=service", func(b *testing.B) {
		want := f.files[opsName("read", opsSmall)]
		req := vfs.OpenRequest{Dir: f.root, Name: []byte(opsName("read", opsSmall)), Disposition: vfs.OpenExisting, Access: entity.ReadData}
		b.ReportAllocs()
		for b.Loop() {
			res, err := f.svc.Open(ctx, f.opens, req)
			if err != nil || res.File.ID != want.id {
				b.Fatalf("Open: file %v, %v; want file %v", res.File.ID, err, want.id)
			}
			b.StopTimer()
			if _, err := f.svc.Close(ctx, f.opens, res.Ref, vfs.Seqs{}); err != nil {
				b.Fatalf("Close: %v", err)
			}
			b.StartTimer()
		}
	})

	list := f.files["list"]
	b.Run("op=ReadDir/via=service", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			page, err := f.svc.ReadDir(ctx, f.call, list.h, 0, vfsPageEntries, vfs.EntryFile)
			if err != nil || !page.EOF || listedFiles(page) != opsListed {
				b.Fatalf("ReadDir: %d files, end %t, %v; want %d and the end", listedFiles(page), page.EOF, err, opsListed)
			}
		}
	})
	b.Run("op=ReadDir/via=direct", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			n := 0
			for l, err := range ns.EntriesPlus(ctx, admin, list.h, 0) {
				if err != nil {
					b.Fatalf("Namespace.EntriesPlus: %v", err)
				}
				if l.File.ID == (entity.FileID{}) {
					b.Fatalf("Namespace.EntriesPlus: %s listed without its file", l.Entry.Name)
				}
				if n++; n == vfsPageEntries {
					break
				}
			}
			if n != opsListed {
				b.Fatalf("Namespace.EntriesPlus: %d entries, want %d", n, opsListed)
			}
		}
	})
}

// listedFiles is how many entries of page are files the listing names,
// "." and ".." left out.
func listedFiles(page vfs.Page) int {
	n := 0
	for _, e := range page.Entries {
		if name := string(e.Name); name != "." && name != ".." && e.File != nil {
			n++
		}
	}
	return n
}

// awaitSpare reports whether err is the journal asking for a retry until
// its pool has made a spare, and if so waits, off the clock, until the pool
// holds the scale's spares again.
//
// decision: a write the journal refuses for want of a spare is retried once
// the pool has refilled, and the wait is not timed: the figure is the call's,
// and the pool's own rate is the journal's to measure (J1 to J3). Each wait
// is counted in spare-waits/op, so a run the pool held back shows it.
// Withdraw this if the service ever waits for a spare inside the call.
func (f *opsFixture) awaitSpare(b *testing.B, err error) bool {
	var d *vfs.Delay
	if !errors.As(err, &d) || d.Cause != vfs.DelayCapacity {
		return false
	}
	b.StopTimer()
	defer b.StartTimer()
	if err := f.nc.awaitSpares(b.Context(), f.spares); err != nil {
		b.Fatalf("bench: %v", err)
	}
	return true
}

// readBack fails the benchmark unless file reads back as want through the
// service, once the timer has stopped.
func (f *opsFixture) readBack(b *testing.B, file opsFile, want []byte) {
	b.Helper()
	got := make([]byte, len(want))
	rd, err := f.svc.Read(b.Context(), f.call, vfs.Anonymous(file.h), 0, got)
	n := rd.N
	if err != nil || n != len(want) || !bytes.Equal(got, want) {
		b.Fatalf("read back: %d bytes, %v; want the %d written", n, err, len(want))
	}
}
