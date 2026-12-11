package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/cubbit/dittofs/pkg/resources"
)

// The datagram listener's bounds (RFC 20 section 3.1, RFC 24 section 5.1's
// fixed queue).
//
// decision: a datagram past datagramMax is dropped, so every one queued sits
// in the small class, charged 12 KiB with the request overhead, and the queue
// holds at most 3 MiB, under the receive pool. The calls hosts send over UDP,
// NLM's and NSM's, are far smaller: an NFSv3 handle is at most 64 bytes and
// a client's names and owner handles are short. An nlm4_lockargs whose
// cookie, handle, owner and caller name each reach 1,024 bytes is about
// 4.6 KiB, and is dropped. Overturned if oversized drops are seen, then by
// taking the next class.
//
// ponytail: the queue's length and the read buffer are fixed. Make them
// settings if drops are seen while the receive pool is not spent.
const (
	datagramQueue = 256      // the datagrams one socket holds read and not yet served
	datagramMax   = 4 << 10  // the largest datagram served
	datagramRead  = 64 << 10 // one socket's read buffer: any UDP payload, so a datagram's real length is known
)

// errServed is a datagram's connection closing once its one record is
// answered.
var errServed = errors.New("core: the datagram was served")

// datagram is one datagram read and charged: its record, its source and the
// address it reached, unmapped.
type datagram struct {
	rec   *resources.Buf
	src   netip.AddrPort
	local netip.Addr
}

// bindDatagram opens l's datagram socket on a, at port, on its family's
// network as bind does for a stream socket. On the unspecified address it
// asks the kernel for each datagram's destination, which a reply leaves from.
func bindDatagram(ctx context.Context, l *Listener, a netip.Addr, port uint16) (*bound, error) {
	ip, network := a.Unmap(), "udp6"
	if ip.Is4() {
		network = "udp4"
	}
	at := netip.AddrPortFrom(a, port)
	pconn, err := (&net.ListenConfig{}).ListenPacket(ctx, network, netip.AddrPortFrom(ip, port).String())
	if err != nil {
		return nil, fmt.Errorf("listener %q on %s: %w", l.Services, at, err)
	}
	pc := pconn.(*net.UDPConn)
	b := &bound{l: l, pc: pc, pktinfo: ip.IsUnspecified()}
	if b.pktinfo {
		if err := recvPktinfo(pc, ip.Is4()); err != nil {
			_ = pc.Close()
			return nil, fmt.Errorf("listener %q on %s: the destination of each datagram: %w", l.Services, at, err)
		}
	}
	b.addr = netip.AddrPortFrom(a, pc.LocalAddr().(*net.UDPAddr).AddrPort().Port())
	return b, nil
}

// datagramLoop reads b's datagrams until its socket closes, which Stop and a
// Reconfigure that removes its address do. Each datagram is read into one
// buffer of the socket's, then copied into a receive buffer of its real
// length, which TryGet charges to its source without waiting; it is dropped
// past datagramMax, where the pool refuses it, a waiting request ahead of it
// included, and where it finds the queue full: the client retries (RFC 20
// section 3.1). One worker serves the queue, each datagram as a connection of
// one record (serveDatagram). The loop ends once the worker has released what
// the queue still held.
//
// ponytail: one worker per socket, which builds each datagram's stages and
// runs its record to Admit; the request runs on its own goroutine from there.
// Add workers if a profile shows the queue waiting on the one.
//
// ponytail: the loop registers with no Deps.Watch, so a stuck read is not
// reported to the node's liveness. Register it, with an idle at a read
// deadline, if a datagram loop is ever seen stuck.
func (s *Server) datagramLoop(b *bound) {
	defer close(b.loopDone)
	q := make(chan datagram, datagramQueue)
	worked := make(chan struct{})
	go func() {
		defer close(worked)
		for d := range q {
			s.serveDatagram(b, d)
		}
	}()
	defer func() {
		close(q)
		<-worked
	}()
	buf := make([]byte, datagramRead)
	var oob []byte
	if b.pktinfo {
		oob = make([]byte, pktinfoLen)
	}
	for {
		n, oobn, _, src, err := b.pc.ReadMsgUDPAddrPort(buf, oob)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.sh.log.Debug("core: datagram read failed", "err", err, "services", b.l.Services)
			if s.sleep(b, acceptRetryBase) {
				return
			}
			continue
		}
		from := src.Addr().Unmap()
		if n > datagramMax {
			s.dropDatagram(b, src, "past the size served")
			continue
		}
		rec, ok := s.recv.TryGet(from, n)
		if !ok {
			s.dropDatagram(b, src, "the receive pool")
			continue
		}
		// TryGet(n) gives cap(rec.B) >= n: the append stays in charged bytes.
		rec.B = append(rec.B, buf[:n]...)
		d := datagram{rec: rec, src: src, local: b.addr.Addr().Unmap()}
		if b.pktinfo {
			d.local = pktinfoDst(oob[:oobn])
		}
		select {
		case q <- d:
		default:
			rec.Release()
			s.dropDatagram(b, src, "the queue full")
		}
	}
}

// dropDatagram logs a datagram the loop dropped, which the client retries.
func (s *Server) dropDatagram(b *bound, src netip.AddrPort, why string) {
	s.sh.log.Debug("core: datagram dropped", "reason", why, "from", src, "services", b.l.Services)
	if s.onDrop != nil {
		s.onDrop()
	}
}

// serveDatagram serves one datagram as a connection of one record: the
// settings snapshot, the protocol's stages and the pipeline, as serveConn
// builds them, with the datagram's source as Remote and the address it
// reached as Local; a writer that sends each message as one datagram to the
// source, from that address; no connection count, no connection-state charge,
// no deadline and no connection series. Its record runs as a connection's
// does, and the connection closes once nothing runs on it and its replies
// are sent. One whose socket closed before it was taken is released unserved,
// and one the registry refuses, the server no longer serving, is torn down
// unserved (RFC 20 sections 3.1 and 3.2).
func (s *Server) serveDatagram(b *bound, d datagram) {
	if s.onDatagram != nil {
		s.onDatagram()
	}
	select {
	case <-b.stopped:
		d.rec.Release()
		return
	default:
	}
	snap := *s.settings.Load()
	nc := &datagramConn{pc: b.pc, to: d.src}
	if b.pktinfo {
		nc.oob = pktinfoSrc(d.local)
	}
	c := &Conn{
		nc:         nc,
		srv:        s,
		snap:       snap,
		sh:         s.sh,
		series:     s.sh.label(b.l.label),
		remote:     d.src.Addr().Unmap(),
		remoteAddr: d.src,
		local:      d.local,
		accept:     b,
		service:    b.l.Services[0],
		since:      time.Now(),
		datagram:   true,
		done:       make(chan struct{}),
		decodeSem:  make(chan struct{}, 1),
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	st, err := withDefaults(b.l.Protocol.NewConn(c))
	if err != nil {
		d.rec.Release()
		c.Close(err)
		c.teardown()
		return
	}
	c.series = s.sh.label(st.Protocol)
	c.series.in.Add(float64(len(d.rec.B)))
	f := b.l.Protocol.Framer()
	record, _ := f.MaxRecord()
	c.w = newWriter(nc, f, 0, func(err error) { c.Close(fmt.Errorf("%w: %w", errAtWrite, err)) }, c.series.out)
	c.w.datagram = true
	c.p = newPipeline(c.sh, st, link{
		ctx:            c.ctx,
		remote:         c.remote,
		set:            snap,
		record:         record,
		out:            c.w.out,
		close:          c.Close,
		closeAfterSent: c.closeAfterSent,
	})
	if !s.register(c) {
		d.rec.Release()
		c.Close(errStop)
		c.teardown()
		return
	}
	c.p.serve(d.rec)
	go func() {
		// The record ran to its end or the connection closed: either way
		// the teardown sends what the writer holds, within its grace.
		_ = c.p.wait(c.ctx)
		c.closeAfterSent(errServed)
		c.teardown()
	}()
}

// datagramConn is the net.Conn a datagram's connection writes through: each
// Write one datagram to the source, from the address the datagram reached.
// The socket is the listener's, shared by every datagram it reads, so a
// connection's deadlines and its close leave it alone, and nothing reads
// through it.
type datagramConn struct {
	pc  *net.UDPConn
	to  netip.AddrPort
	oob []byte // the source address a reply leaves from, on an unspecified bind; nil elsewhere
}

func (d *datagramConn) Write(b []byte) (int, error) {
	n, _, err := d.pc.WriteMsgUDPAddrPort(b, d.oob, d.to)
	return n, err
}

func (d *datagramConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (d *datagramConn) Close() error                     { return nil }
func (d *datagramConn) LocalAddr() net.Addr              { return d.pc.LocalAddr() }
func (d *datagramConn) RemoteAddr() net.Addr             { return net.UDPAddrFromAddrPort(d.to) }
func (d *datagramConn) SetDeadline(time.Time) error      { return nil }
func (d *datagramConn) SetReadDeadline(time.Time) error  { return nil }
func (d *datagramConn) SetWriteDeadline(time.Time) error { return nil }
