//go:build vfs_load && linux

package integration

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The read path's figures: the file it reads, the size of each read, the
// size of each write that fills it, which is the size of each journal record
// the file is held in, the journal's shape, and the pool sizes the node's
// budgets take.
const (
	rpFile    = 256 << 20
	rpRead    = 64 << 10
	rpWrite   = 1 << 20   // a kernel client's wsize
	rpSegment = 256 << 20 // the format's own segment cap
	rpStreams = 4
	rpPool    = 512 << 20 // the node's poolCeiling
	rpConns   = 4096      // the node's connectionLimit
	rpSeed    = 0x7e
	rpOffsets = 1 << 16 // the offsets one run cycles through

	// The small scale's file and segment cap: a hosted runner's run only
	// checks that every sub-benchmark still runs.
	rpSmallFile    = 8 << 20
	rpSmallSegment = 4 << 20
)

// rpWriteEnv overrides rpWrite, so a run compares the record sizes a read
// lands in: a divisor of rpFile.
const rpWriteEnv = "DITTOFS_READPATH_WRITE"

// NFSv3 over RPC as the benchmark's client sends and reads it (RFC 5531
// sections 9 and 11, RFC 1813 section 3.3.6).
const (
	progNFS3   = 100003
	versNFS3   = 3
	procNull3  = 0
	procRead3  = 6
	xdrWord    = 4
	rpMarkLen  = xdrWord
	rpLastFrag = 1 << 31
	// The accepted reply's head: xid, msg_type, reply_stat, the verifier's
	// flavour and length, accept_stat.
	rpcReplyHead = 6 * xdrWord
	// fattr3: type, mode, nlink, uid, gid, size, used, rdev, fsid, fileid
	// and the three times, 21 words (RFC 1813 section 2.6).
	fattr3Len = 21 * xdrWord
	// READ3res's words before its data: status, post_op_attr's
	// attributes_follow and the fattr3 it is followed by, count, eof, the
	// data's length.
	read3Head   = 5*xdrWord + fattr3Len
	rpReplyHead = rpcReplyHead + read3Head
)

// readPathFixture is one file of rpFile bytes written and committed through
// the service of a node composition.
type readPathFixture struct {
	size int // the file's bytes: rpFile, or rpSmallFile at the small scale
	nc   *nodeComposition
	h    vfs.Handle
	id   entity.FileID
	want []byte
}

// composeReadPath builds the composition under the bench directory, on a
// suitable mount whatever the device, at the scale loadScaleEnv names, and
// writes the file in writes of rpWrite bytes, or rpWriteEnv's.
func composeReadPath(b *testing.B) *readPathFixture {
	b.Helper()
	base := loadBase(b)
	_, scale := loadScale(b)
	size, segment := rpFile, int64(rpSegment)
	if scale == "small" {
		size, segment = rpSmallFile, rpSmallSegment
	}
	s := journal.Settings{Streams: rpStreams, SpareTarget: rpStreams}
	journaltest.SetSegmentCap(&s, segment)
	nc := composeNode(b, base, nodeParams{journal: s, suitable: true, clients: 1})
	ctx := b.Context()
	call := nc.clients[0]
	root, _, err := nc.fs.Root(ctx, call, vfs.ShareRef{Path: nc.store.Share.Path})
	if err != nil {
		b.Fatalf("root: %v", err)
	}
	res, err := nc.fs.Create(ctx, call, root, []byte("big"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(vfsFileMode)})
	if err != nil {
		b.Fatalf("create: %v", err)
	}
	want := opsContent(size, rpSeed)
	ref := vfs.Anonymous(res.Handle)
	ws := rpWrite
	if v := os.Getenv(rpWriteEnv); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || size%n != 0 {
			b.Fatalf("%s=%q: want a divisor of %d", rpWriteEnv, v, size)
		}
		ws = n
	}
	for off := 0; off < size; off += ws {
		if _, err := nc.fs.Write(ctx, call, ref, int64(off), want[off:off+ws], vfs.Unstable); err != nil {
			b.Fatalf("write at %d: %v", off, err)
		}
	}
	if _, err := nc.fs.Commit(ctx, call, ref, 0, 0); err != nil {
		b.Fatalf("commit: %v", err)
	}
	if err := nc.e.CommitExistence(ctx, nc.share.ID, res.File.ID); err != nil {
		b.Fatalf("commit existence: %v", err)
	}
	return &readPathFixture{size: size, nc: nc, h: res.Handle, id: res.File.ID, want: want}
}

// readOffsets is rpOffsets read offsets: sequential wraps through the file,
// random draws whole read windows from a seeded source.
func readOffsets(pattern string, size int) []int64 {
	out := make([]int64, rpOffsets)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range out {
		if pattern == "seq" {
			out[i] = int64(i*rpRead) % int64(size)
		} else {
			out[i] = int64(r.IntN(size/rpRead)) * rpRead
		}
	}
	return out
}

// BenchmarkReadPath times 64 KiB reads of a committed 256 MiB file, 8 MiB at
// the small scale, at each
// layer, so benchstat locates where a read's time goes: the engine's Read,
// cold after a restart and warm; the engine's and the service's Read from
// every processor at once on the one file; each alone, sequential and
// random, the service as an NFSv3 caller (ProofTicket) and as an AUTH_SYS
// one (sys); and NFSv3 READ over TCP loopback through the NFS adapter with
// 1, 8 and 32 calls outstanding, beside NULL's, the RPC path's floor.
func BenchmarkReadPath(b *testing.B) {
	f := composeReadPath(b)
	ctx := b.Context()
	share, id := f.nc.share.ID, f.id
	call := f.nc.clients[0]
	ref := vfs.Anonymous(f.h)
	check := func(b *testing.B, off int64, got []byte) {
		if !bytes.Equal(got, f.want[off:off+rpRead]) {
			b.Fatalf("read at %d: the bytes differ from the file's", off)
		}
	}
	// One sequential pass after a restart, the journal's files dropped from
	// the page cache first, so the pass reads the device.
	b.Run("via=engine-cold/seq-pass", func(b *testing.B) {
		buf := make([]byte, rpRead)
		b.SetBytes(int64(f.size))
		for b.Loop() {
			b.StopTimer()
			f.nc.restart(b)
			dropCache(b, f.nc.journal)
			b.StartTimer()
			for off := int64(0); off < int64(f.size); off += rpRead {
				if n, err := f.nc.e.Read(ctx, share, id, off, buf); err != nil || n != rpRead {
					b.Fatalf("Engine.Read at %d: %d, %v", off, n, err)
				}
			}
		}
		check(b, int64(f.size-rpRead), buf)
	})
	b.Run("via=engine-warm/seq-pass", func(b *testing.B) {
		buf := make([]byte, rpRead)
		b.SetBytes(int64(f.size))
		for b.Loop() {
			for off := int64(0); off < int64(f.size); off += rpRead {
				if n, err := f.nc.e.Read(ctx, share, id, off, buf); err != nil || n != rpRead {
					b.Fatalf("Engine.Read at %d: %d, %v", off, n, err)
				}
			}
		}
	})
	for _, via := range []string{"engine", "service"} {
		b.Run("via="+via+"-par/rand", func(b *testing.B) {
			b.SetBytes(rpRead)
			b.ReportAllocs()
			b.SetParallelism(1) // GOMAXPROCS goroutines, one file
			var seed atomic.Uint64
			b.RunParallel(func(pb *testing.PB) {
				buf := make([]byte, rpRead)
				r := rand.New(rand.NewPCG(seed.Add(1), 3))
				for pb.Next() {
					off := int64(r.IntN(f.size/rpRead)) * rpRead
					var n int
					var err error
					if via == "engine" {
						n, err = f.nc.e.Read(ctx, share, id, off, buf)
					} else {
						var rd vfs.ReadResult
						rd, err = f.nc.fs.Read(ctx, call, ref, off, buf)
						n = rd.N
					}
					if err != nil || n != rpRead {
						b.Errorf("Read at %d: %d, %v", off, n, err)
						return
					}
				}
			})
		})
	}
	addr := f.serveNFS(b) // before the service runs too, so its AUTH_SYS-shaped caller is admitted
	for _, pattern := range []string{"seq", "rand"} {
		b.Run("via=engine/"+pattern, func(b *testing.B) {
			buf := make([]byte, rpRead)
			offs := readOffsets(pattern, f.size)
			b.SetBytes(rpRead)
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				off := offs[i%len(offs)]
				i++
				if n, err := f.nc.e.Read(ctx, share, id, off, buf); err != nil || n != rpRead {
					b.Fatalf("Engine.Read at %d: %d, %v", off, n, err)
				}
			}
			check(b, offs[(i-1)%len(offs)], buf)
		})
		b.Run("via=service-sys/"+pattern, func(b *testing.B) {
			sys := vfs.Call{Caps: vfs.NFSv3Caps, Identity: vfs.Identity{Proof: vfs.ProofClaimed, Protection: vfs.ProtectionNone,
				Claims: vfs.Claims{UID: clientUID, GID: clientUID}, Client: netip.MustParseAddr("127.0.0.1")}}
			buf := make([]byte, rpRead)
			offs := readOffsets(pattern, f.size)
			b.SetBytes(rpRead)
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				off := offs[i%len(offs)]
				i++
				if rd, err := f.nc.fs.Read(ctx, sys, ref, off, buf); err != nil || rd.N != rpRead {
					b.Fatalf("Read at %d: %d, %v", off, rd.N, err)
				}
			}
			check(b, offs[(i-1)%len(offs)], buf)
		})
		b.Run("via=service/"+pattern, func(b *testing.B) {
			buf := make([]byte, rpRead)
			offs := readOffsets(pattern, f.size)
			b.SetBytes(rpRead)
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				off := offs[i%len(offs)]
				i++
				if rd, err := f.nc.fs.Read(ctx, call, ref, off, buf); err != nil || rd.N != rpRead {
					b.Fatalf("Read at %d: %d, %v", off, rd.N, err)
				}
			}
			check(b, offs[(i-1)%len(offs)], buf)
		})
	}

	depths := []int{1, 8, 32}
	for _, depth := range depths {
		b.Run(fmt.Sprintf("via=nfs3-null/depth=%d", depth), func(b *testing.B) { f.nfsReads(b, addr, "null", depth) })
	}
	for _, depth := range depths {
		for _, pattern := range []string{"seq", "rand"} {
			b.Run(fmt.Sprintf("via=nfs3/depth=%d/%s", depth, pattern), func(b *testing.B) {
				f.nfsReads(b, addr, pattern, depth)
			})
		}
	}
}

// dropCache asks the kernel to drop every file under dir from the page
// cache. A file gone by the time the walk reaches it, such as a spare the
// journal renames into place while the walk runs, has nothing left to drop.
func dropCache(b *testing.B, dir string) {
	b.Helper()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		fh, err := os.Open(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer fh.Close()
		return unix.Fadvise(int(fh.Fd()), 0, 0, unix.FADV_DONTNEED)
	})
	if err != nil {
		b.Fatalf("drop the page cache: %v", err)
	}
}

// serveNFS starts the NFS adapter over the composition's service, its
// share exported to AUTH_SYS, and answers its TCP address.
func (f *readPathFixture) serveNFS(b *testing.B) netip.AddrPort {
	b.Helper()
	ctx, cp := b.Context(), f.nc.store.Store.ControlPlane()
	pol, err := cp.ExportPolicy(ctx, f.nc.share.ID)
	if err != nil {
		b.Fatal(err)
	}
	if err := pol.MinProof.UnmarshalText([]byte("none")); err != nil {
		b.Fatal(err)
	}
	if err := pol.MinProtection.UnmarshalText([]byte("none")); err != nil {
		b.Fatal(err)
	}
	pol.Flavors = pol.Flavors[:0]
	pol.Flavors = slices.Grow(pol.Flavors, 1)[:1]
	if err := pol.Flavors[0].UnmarshalText([]byte("sys")); err != nil {
		b.Fatal(err)
	}
	if _, err := cp.PutExportPolicy(ctx, pol, pol.Version); err != nil {
		b.Fatal(err)
	}
	bud := &resources.Budgets{
		Receive:    resources.NewWaitBudget("receive", rpPool),
		Reply:      resources.NewWaitBudget("reply", rpPool),
		Connection: resources.NewBudget("connection", rpPool),
		Hold:       resources.NewBudget("hold", rpPool),
		Conns:      resources.NewConnLimit(rpConns),
	}
	s := settings.DefaultNFS()
	s.Versions = settings.VersionRange{Min: "3", Max: "4.2"}
	s.Port = 0
	s.Addrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	srv, err := nfs.New(adapter.Deps{VFS: f.nc.fs.Timed(), Budgets: bud, Metrics: metrics.New("bench", "bench")}, s)
	if err != nil {
		b.Fatal(err)
	}
	if err := srv.Start(ctx); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = srv.Stop(b.Context()) })
	return srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0]
}

// nfsReads times b.N NFSv3 READs of rpRead bytes on one connection, or
// NULLs when pattern is "null", depth of them outstanding at once: the calls
// are written by one goroutine and the replies read into one reused buffer
// by another, as a kernel client's transport does.
func (f *readPathFixture) nfsReads(b *testing.B, addr netip.AddrPort, pattern string, depth int) {
	conn, err := net.Dial("tcp", addr.String())
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	offs := readOffsets(pattern, f.size)
	cred := nfsclient.AuthSys(clientUID, clientUID)
	// One record per offset, encoded before the timer starts.
	recs := make([][]byte, len(offs))
	for i, off := range offs {
		args := binary.BigEndian.AppendUint32(nil, uint32(len(f.h)))
		args = append(args, f.h...)
		for len(args)%xdrWord != 0 {
			args = append(args, 0)
		}
		args = binary.BigEndian.AppendUint64(args, uint64(off))
		args = binary.BigEndian.AppendUint32(args, rpRead)
		c := nfsclient.Call{Prog: progNFS3, Vers: versNFS3, Proc: procRead3, Cred: cred, Args: args}
		if pattern == "null" {
			c.Proc, c.Args = procNull3, nil
		}
		body := nfsclient.Encode(uint32(i+1), c)
		rec := binary.BigEndian.AppendUint32(nil, rpLastFrag|uint32(len(body)))
		recs[i] = append(rec, body...)
	}
	slots := make(chan struct{}, depth)
	errs := make(chan error, 1)
	if pattern != "null" {
		b.SetBytes(rpRead)
	}
	b.ReportAllocs()
	b.ResetTimer()
	go func() {
		for i := range b.N {
			slots <- struct{}{}
			rec := recs[i%len(recs)]
			binary.BigEndian.PutUint32(rec[rpMarkLen:], uint32(i+1)) // a fresh XID, so no reply comes from the replay cache
			if _, err := conn.Write(rec); err != nil {
				errs <- err
				return
			}
		}
	}()
	reply := make([]byte, rpReplyHead+rpRead)
	var mark [rpMarkLen]byte
	for i := range b.N {
		if _, err := io.ReadFull(conn, mark[:]); err != nil {
			b.Fatalf("reply %d: %v", i, err)
		}
		m := binary.BigEndian.Uint32(mark[:])
		n := int(m &^ rpLastFrag)
		if m&rpLastFrag == 0 || n > len(reply) {
			b.Fatalf("reply %d: fragment of %d bytes, last %v", i, n, m&rpLastFrag != 0)
		}
		if _, err := io.ReadFull(conn, reply[:n]); err != nil {
			b.Fatalf("reply %d: %v", i, err)
		}
		if pattern == "null" {
			<-slots
			continue
		}
		if n != rpReplyHead+rpRead {
			b.Fatalf("reply %d: %d bytes, want %d: %x", i, n, rpReplyHead+rpRead, reply[:min(n, 64)])
		}
		<-slots
		select {
		case err := <-errs:
			b.Fatal(err)
		default:
		}
		if i == b.N-1 {
			// Replies on one connection may come out of order; check the
			// last one's data against the offset its XID names.
			xid := binary.BigEndian.Uint32(reply)
			off := offs[(int(xid)-1)%len(offs)]
			if !bytes.Equal(reply[rpReplyHead:n], f.want[off:off+rpRead]) {
				b.Fatalf("reply xid %d: the data differ from the file's at %d", xid, off)
			}
		}
	}
}
