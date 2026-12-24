// Command nfsops measures one NFS server with the scripted client, never a
// kernel mount, whose attribute cache would answer most small calls without
// sending them (RFC 20 section 6.10). It mounts the export over MOUNT v3 and
// runs one NFSv3 operation:
//
//	getattr  GETATTR of the export's root
//	lookup   LOOKUP of one file in the root, which it creates first
//	write    a 4 KiB WRITE probe, one at a time on a connection of its own,
//	         while a second connection keeps -depth 4 KiB WRITEs in flight,
//	         both in order over their files or, with -random, at random
//	         offsets
//
// getattr and lookup keep -depth calls in flight on each of -conns
// connections for -for; write runs for -for too. It prints one JSON object:
// the calls answered and the seconds they took, for write the load's, and for
// write the probes' count and their 99th percentile latency. Every call goes
// out as AUTH_SYS root from a reserved port, which a server exporting with
// secure requires. A reply other than NFS3_OK fails the run, as does a WRITE
// the server took less of than it was sent.
//
//	nfsops -nfs 127.0.0.1:2049 -mount 127.0.0.1:20048 -export /srv/data -op getattr -conns 8 -depth 32 -for 20s
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
)

// The programs and procedures nfsops calls: MOUNT v3's MNT (RFC 1813
// Appendix I) and NFSv3's GETATTR, LOOKUP, WRITE and CREATE (RFC 1813
// section 3.3).
const (
	progNFS   = 100003
	progMount = 100005
	vers3     = 3

	procMnt     = 1
	procGetattr = 1
	procLookup  = 3
	procWrite   = 7
	procCreate  = 8
)

// The values the calls carry and the replies are read for: an accepted
// reply's SUCCESS (RFC 5531 section 9), NFS3_OK and MNT3_OK (RFC 1813
// sections 2.6 and 5.1.5), createhow3's UNCHECKED (section 3.3.8),
// stable_how's UNSTABLE (section 3.3.7), and a sattr3's set flag and
// time_how's DONT_CHANGE (section 2.6).
const (
	acceptSuccess   = 0
	statusOK        = 0
	createUnchecked = 0
	stableUnstable  = 0
	sattrSet        = 1
	sattrUnset      = 0
	timeDontChange  = 0
)

// The files nfsops makes in the export's root: the one lookup reads, and the
// ones write's load and probe write, other ones at random offsets.
const (
	lookupName   = "nfsops-lookup"
	loadName     = "nfsops-load"
	probeName    = "nfsops-probe"
	randomSuffix = "-random"
	fileMode     = 0o644
)

// A write is 4 KiB at the next 4 KiB of a 64 MiB span of its file, wrapping,
// or at a random one, so the load rewrites a bounded file rather than growing
// one.
const (
	writeSize = 4 << 10
	writeSpan = 64 << 20
)

// The attributes a WRITE's wcc_data may hold before its count, each behind a
// flag saying whether it follows: a pre_op_attr's wcc_attr, its size, mtime
// and ctime, and a post_op_attr's fattr3 (RFC 1813 sections 2.6 and 3.3.7).
const (
	size3Len    = 8
	nfstime3Len = 8
	wccAttrLen  = size3Len + 2*nfstime3Len
	fattr3Len   = 84
)

// The reserved ports a connection is made from, the highest free first, as
// bindresvport takes them: a server exporting with secure answers no other.
const (
	reservedLow  = 600
	reservedHigh = 1023
)

// percentileQ is the quantile write reports, and backstop how long past -for
// a run waits on a server that stopped answering before it fails.
const (
	percentileQ = 0.99
	backstop    = time.Minute
)

// asRoot is every call's credential: AUTH_SYS uid 0 and gid 0, which both
// servers the night measures leave unsquashed.
var asRoot = nfsclient.AuthSys(0, 0)

// options is one run: the servers, the export, the operation, its
// connections, depth and length, whether write's offsets are random, and how a
// connection is made.
type options struct {
	nfs, mount netip.AddrPort
	export     string
	op         string
	conns      int
	depth      int
	random     bool
	length     time.Duration
	dial       func(context.Context, netip.AddrPort) (*nfsclient.Client, error)
}

// result is what a run prints. For write, conns and depth are the load's,
// calls its answered writes, and probes and p99_ms the probe's.
type result struct {
	Op      string  `json:"op"`
	Conns   int     `json:"conns"`
	Depth   int     `json:"depth"`
	Calls   int     `json:"calls"`
	Seconds float64 `json:"seconds"`
	Probes  int     `json:"probes,omitempty"`
	P99Ms   float64 `json:"p99_ms,omitempty"`
}

func main() {
	var o options
	var nfsAt, mountAt string
	flag.StringVar(&nfsAt, "nfs", "", "the NFS server, host:port")
	flag.StringVar(&mountAt, "mount", "", "the MOUNT server, host:port (default the NFS server)")
	flag.StringVar(&o.export, "export", "", "the export's path, as MNT names it")
	flag.StringVar(&o.op, "op", "", "getattr, lookup or write")
	flag.IntVar(&o.conns, "conns", 1, "connections, for getattr and lookup")
	flag.IntVar(&o.depth, "depth", 1, "calls in flight on each connection; for write, on the load's")
	flag.BoolVar(&o.random, "random", false, "for write, random offsets instead of in order")
	flag.DurationVar(&o.length, "for", 20*time.Second, "how long the calls go on")
	flag.Parse()
	if mountAt == "" {
		mountAt = nfsAt
	}
	var err error
	if o.nfs, err = netip.ParseAddrPort(nfsAt); err == nil {
		o.mount, err = netip.ParseAddrPort(mountAt)
	}
	if err != nil {
		fail(err)
	}
	o.dial = dialReserved

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Stdout, o); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "nfsops:", err)
	os.Exit(1)
}

// run mounts o's export, runs o's operation and writes its result to w.
func run(ctx context.Context, w io.Writer, o options) error {
	switch {
	case o.op != "getattr" && o.op != "lookup" && o.op != "write":
		return fmt.Errorf("no operation %q: getattr, lookup or write", o.op)
	case o.export == "" || o.conns < 1 || o.depth < 1 || o.length <= 0:
		return errors.New("an export, and -conns, -depth and -for above zero")
	}
	ctx, cancel := context.WithTimeout(ctx, o.length+backstop)
	defer cancel()

	root, err := mount(ctx, o)
	if err != nil {
		return err
	}
	var res result
	switch o.op {
	case "getattr":
		var a nfswire.Writer
		a.Opaque(root)
		res, err = rate(ctx, o, procGetattr, a.Bytes())
	case "lookup":
		if _, err = file(ctx, o, root, lookupName); err == nil {
			res, err = rate(ctx, o, procLookup, dirop(root, lookupName))
		}
	case "write":
		res, err = writeUnderLoad(ctx, o, root)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", o.op, err)
	}
	res.Op = o.op
	return json.NewEncoder(w).Encode(res)
}

// mount answers the root handle of o's export, from MNT on a connection of
// its own.
func mount(ctx context.Context, o options) ([]byte, error) {
	c, err := o.dial(ctx, o.mount)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	var a nfswire.Writer
	a.String(o.export)
	r, err := call(ctx, c, progMount, procMnt, a.Bytes())
	if err != nil {
		return nil, fmt.Errorf("MNT %s: %w", o.export, err)
	}
	return r.Opaque()
}

// file creates name in dir, UNCHECKED so a file already there is kept, and
// answers its handle, which it looks up, since CREATE need not return one;
// both on a connection of its own.
func file(ctx context.Context, o options, dir []byte, name string) ([]byte, error) {
	c, err := o.dial(ctx, o.nfs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	var a nfswire.Writer
	a.Opaque(dir)
	a.String(name)
	a.Uint32(createUnchecked)
	a.Uint32(sattrSet)
	a.Uint32(fileMode)
	a.Uint32(sattrUnset) // uid
	a.Uint32(sattrUnset) // gid
	a.Uint32(sattrUnset) // size
	a.Uint32(timeDontChange)
	a.Uint32(timeDontChange)
	if _, err := call(ctx, c, progNFS, procCreate, a.Bytes()); err != nil {
		return nil, fmt.Errorf("CREATE %s: %w", name, err)
	}
	r, err := call(ctx, c, progNFS, procLookup, dirop(dir, name))
	if err != nil {
		return nil, fmt.Errorf("LOOKUP %s: %w", name, err)
	}
	return r.Opaque()
}

// dirop is a diropargs3: the directory's handle and a name in it.
func dirop(dir []byte, name string) []byte {
	var a nfswire.Writer
	a.Opaque(dir)
	a.String(name)
	return a.Bytes()
}

// call sends one call of prog's version 3 on c and answers a reader of its
// result past the status.
func call(ctx context.Context, c *nfsclient.Client, prog, proc uint32, args []byte) (*nfswire.Reader, error) {
	rep, err := c.Do(ctx, nfsclient.Call{Prog: prog, Vers: vers3, Proc: proc, Cred: asRoot, Args: args})
	if err != nil {
		return nil, err
	}
	return ok(rep)
}

// ok answers a reader of rep's result past its status, which leads every
// NFSv3 and MOUNT v3 result, or why rep is no accepted success with status 0.
func ok(rep nfsclient.Reply) (*nfswire.Reader, error) {
	if rep.Denied {
		return nil, fmt.Errorf("the call is denied, stat %d", rep.Stat)
	}
	if rep.Stat != acceptSuccess {
		return nil, fmt.Errorf("the call's accept state is %d", rep.Stat)
	}
	r := nfswire.NewReader(rep.Body)
	st, err := r.Uint32()
	if err != nil {
		return nil, err
	}
	if st != statusOK {
		return nil, fmt.Errorf("status %d", st)
	}
	return r, nil
}

// accepted is ok's verdict on rep alone, for a call whose results nfsops
// does not read.
func accepted(rep nfsclient.Reply) error {
	_, err := ok(rep)
	return err
}

// wrote is ok's verdict on a WRITE's rep, and a short write's refusal: the
// count of bytes the server took, which follows the file's wcc_data, must be
// every byte sent.
func wrote(rep nfsclient.Reply) error {
	r, err := ok(rep)
	if err != nil {
		return err
	}
	for _, attrs := range []int{wccAttrLen, fattr3Len} {
		follows, err := r.Uint32()
		if err == nil && follows != 0 {
			_, err = r.Fixed(attrs)
		}
		if err != nil {
			return fmt.Errorf("WRITE's wcc_data: %w", err)
		}
	}
	count, err := r.Uint32()
	if err != nil {
		return fmt.Errorf("WRITE's count: %w", err)
	}
	if count != writeSize {
		return fmt.Errorf("WRITE took %d of %d bytes", count, writeSize)
	}
	return nil
}

// rate keeps o.depth calls of proc over args in flight on each of o.conns
// connections, all dialed before the clock starts, for o.length, and answers
// the calls answered and the time they took, the last ones' drain included.
func rate(ctx context.Context, o options, proc uint32, args []byte) (result, error) {
	conns := make([]*nfsclient.Client, 0, o.conns)
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for range o.conns {
		c, err := o.dial(ctx, o.nfs)
		if err != nil {
			return result{}, err
		}
		conns = append(conns, c)
	}
	next := func() nfsclient.Call {
		return nfsclient.Call{Prog: progNFS, Vers: vers3, Proc: proc, Cred: asRoot, Args: args}
	}
	start := time.Now()
	calls := make([]int, len(conns))
	errs := make([]error, len(conns))
	var wg sync.WaitGroup
	for i, c := range conns {
		wg.Go(func() { calls[i], errs[i] = keep(ctx, c, o.depth, start.Add(o.length), next, accepted) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return result{}, err
	}
	total := 0
	for _, n := range calls {
		total += n
	}
	return result{Conns: o.conns, Depth: o.depth, Calls: total, Seconds: time.Since(start).Seconds()}, nil
}

// keep holds depth calls in flight on c, each the next of next, sending one
// as each reply comes until until, then waits out the rest, and answers how
// many were answered. A reply check refuses ends it with an error.
func keep(ctx context.Context, c *nfsclient.Client, depth int, until time.Time, next func() nfsclient.Call, check func(nfsclient.Reply) error) (int, error) {
	var xid uint32
	send := func() error {
		xid++
		return c.Send(nfsclient.Encode(xid, next()))
	}
	inFlight, answered := 0, 0
	for inFlight < depth {
		if err := send(); err != nil {
			return answered, err
		}
		inFlight++
	}
	for inFlight > 0 {
		rec, err := c.Read(ctx)
		if err != nil {
			return answered, err
		}
		rep, err := nfsclient.Decode(rec)
		if err == nil {
			err = check(rep)
		}
		if err != nil {
			return answered, fmt.Errorf("call %d: %w", rep.XID, err)
		}
		inFlight--
		answered++
		if time.Now().Before(until) {
			if err := send(); err != nil {
				return answered, err
			}
			inFlight++
		}
	}
	return answered, nil
}

// writeUnderLoad times one 4 KiB WRITE at a time to the probe's file, on a
// connection of its own, while a second connection keeps o.depth 4 KiB
// WRITEs to the load's file in flight, both for o.length.
//
// decision: both write UNSTABLE, as a client's buffered writes go out, so the
// probe times the request path under load and not the device's flush, which
// a COMMIT pays and the throughput points measure.
//
// decision: random offsets go to files of their own, empty at first, not to
// the ones a run in order filled: writes at random leave holes among the
// data until the span is full, and a server that looks for them on each write
// pays for it there alone.
func writeUnderLoad(ctx context.Context, o options, root []byte) (result, error) {
	suffix := ""
	if o.random {
		suffix = randomSuffix
	}
	loadFH, err := file(ctx, o, root, loadName+suffix)
	if err != nil {
		return result{}, err
	}
	probeFH, err := file(ctx, o, root, probeName+suffix)
	if err != nil {
		return result{}, err
	}
	load, err := o.dial(ctx, o.nfs)
	if err != nil {
		return result{}, err
	}
	defer func() { _ = load.Close() }()
	probe, err := o.dial(ctx, o.nfs)
	if err != nil {
		return result{}, err
	}
	defer func() { _ = probe.Close() }()

	start := time.Now()
	until := start.Add(o.length)
	var calls int
	var loadErr error
	var wg sync.WaitGroup
	wg.Go(func() { calls, loadErr = keep(ctx, load, o.depth, until, writes(loadFH, o.random), wrote) })
	var took []time.Duration
	var probeErr error
	next := writes(probeFH, o.random)
	for probeErr == nil && time.Now().Before(until) {
		t0 := time.Now()
		var rep nfsclient.Reply
		if rep, probeErr = probe.Do(ctx, next()); probeErr == nil {
			probeErr = wrote(rep)
		}
		took = append(took, time.Since(t0))
	}
	wg.Wait()
	if err := errors.Join(loadErr, probeErr); err != nil {
		return result{}, err
	}
	if len(took) == 0 {
		return result{}, errors.New("no probe was sent")
	}
	p99 := percentile(took, percentileQ)
	return result{
		Conns: 1, Depth: o.depth, Calls: calls, Seconds: time.Since(start).Seconds(),
		Probes: len(took), P99Ms: float64(p99) / float64(time.Millisecond),
	}, nil
}

// writes is the UNSTABLE WRITEs of fh, 4 KiB of a fixed pattern each, at
// offsets that step through the span and wrap or, for random, at ones drawn
// over it, the same ones on every run so two servers answer the same writes.
func writes(fh []byte, random bool) func() nfsclient.Call {
	data := make([]byte, writeSize)
	for i := range data {
		data[i] = byte(i) // not zeros, which a server may store as a hole
	}
	draw := rand.New(rand.NewPCG(1, 1))
	var next uint64
	return func() nfsclient.Call {
		off := next
		if random {
			off = writeSize * draw.Uint64N(writeSpan/writeSize)
		}
		next = (next + writeSize) % writeSpan
		var a nfswire.Writer
		a.Opaque(fh)
		a.Uint64(off)
		a.Uint32(writeSize)
		a.Uint32(stableUnstable)
		a.Opaque(data)
		return nfsclient.Call{Prog: progNFS, Vers: vers3, Proc: procWrite, Cred: asRoot, Args: a.Bytes()}
	}
}

// percentile is the q quantile of ds by the nearest rank: of ds sorted, the
// ceil(q n)-th. ds holds at least one duration.
func percentile(ds []time.Duration, q float64) time.Duration {
	s := slices.Sorted(slices.Values(ds))
	return s[max(int(math.Ceil(q*float64(len(s))))-1, 0)]
}

// dialReserved connects to addr from the highest reserved port it can bind,
// skipping one held, as by a connection still in TIME_WAIT.
func dialReserved(ctx context.Context, addr netip.AddrPort) (*nfsclient.Client, error) {
	for port := reservedHigh; port >= reservedLow; port-- {
		d := net.Dialer{LocalAddr: &net.TCPAddr{Port: port}}
		conn, err := d.DialContext(ctx, "tcp", addr.String())
		if err == nil {
			return nfsclient.Over(conn), nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) && !errors.Is(err, syscall.EADDRNOTAVAIL) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("no reserved port from %d to %d is free to connect to %s", reservedLow, reservedHigh, addr)
}
