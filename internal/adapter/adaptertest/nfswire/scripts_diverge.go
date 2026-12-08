package nfswire

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"syscall"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
)

// The scripts of the NFS divergence list's first three entries: each provokes
// the one difference its entry excuses, and nothing else that differs.

// udpWait is how long the UDP probe reads for each NULL's reply. A reply
// from a server on the same bridge comes within a millisecond; none in the
// whole wait is the answer of a server that serves no NFS or MOUNT over
// UDP. No clock reaches a remote server, so the bounded wait is the
// assertion.
const udpWait = time.Second

// udpNull is the probe of NFS and MOUNT over UDP: one NULL of NFSv3 and
// one of MOUNT, each a datagram of its own with no record mark (RFC 5531
// section 11 marks records over TCP alone), sent to the port the program
// serves TCP on. A reply is recorded as a step; no reply within udpWait
// is not an error, since it is one of the two answers the diff compares.
var udpNull = script{
	name:   "udp-null",
	areas:  []string{"negotiation"},
	labels: []string{"NULL (0)", "Call (0)"},
	run:    runUDPNull,
}

var _ = register(udpNull)

// runUDPNull sends the udp-null script over s.
func runUDPNull(ctx context.Context, s *session) error {
	for i, n := range []struct {
		name       string
		prog, vers uint32
		addr       netip.AddrPort
	}{
		{"nfs3-null-udp", progNFS, nfsV3, s.nfsAddr},
		{"mount-null-udp", progMount, mountV3, s.mountAddr},
	} {
		// A socket per program: over a connected UDP socket an ICMP
		// unreachable that one datagram provokes fails the socket's next
		// call, which would stop the second probe before it is sent.
		c, err := nfsclient.DialUDP(ctx, netip.Addr{}, n.addr)
		if err != nil {
			return fmt.Errorf("nfswire: %s: %w", n.name, err)
		}
		wait, cancel := context.WithTimeout(ctx, udpWait)
		// One XID per probe: both may reach one port, and a second call
		// carrying the first's XID reads as a retransmission of it.
		xid := uint32(i + 1)
		call := nfsclient.Call{XID: &xid, Prog: n.prog, Vers: n.vers, Proc: procNull, Cred: s.cred}
		reply, err := c.Do(wait, call)
		cancel()
		_ = c.Close()
		switch {
		case err == nil:
			s.sent = append(s.sent, step{name: n.name, prog: n.prog, vers: n.vers, proc: procNull, body: reply.Body})
		case ctx.Err() != nil:
			return fmt.Errorf("nfswire: %s: %w", n.name, ctx.Err())
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, syscall.ECONNREFUSED):
			// No reply: no server reads the port, or one that does
			// answers nothing over UDP.
		default:
			return fmt.Errorf("nfswire: %s: %w", n.name, err)
		}
	}

	return nil
}

// courtesyFile is the file courtesy-lease opens and locks in the export.
const courtesyFile = "courtesy-lease"

// courtesyLease lets a client's lease run out while it holds an open and a
// lock that nothing conflicts with, then sends SEQUENCE alone: a server
// that keeps courtesy clients answers NFS4_OK and renews the lease, one
// that keeps none answers the session gone (RFC 8881 sections 8.3 and
// 18.46.3). It sends nothing after that SEQUENCE, since every later call
// of a client one server forgot would differ too.
var courtesyLease = script{
	name:  "courtesy-lease",
	areas: []string{"sessions", "opens", "locks"},
	labels: []string{
		"EXCHANGE_ID (42)", "CREATE_SESSION (43)", "SEQUENCE (53)", "RECLAIM_COMPLETE (58)",
		"PUTROOTFH (24)", "LOOKUP (15)", "OPEN (18)", "GETFH (10)", "PUTFH (22)", "LOCK (12)",
		"OK (0)",
	},
	run: runCourtesyLease,
}

var _ = register(courtesyLease)

// runCourtesyLease sends the courtesy-lease script over s.
func runCourtesyLease(ctx context.Context, s *session) error {
	c, err := newClient41(ctx, s, minor1, "nfswire-courtesy-lease")
	if err != nil {
		return err
	}
	opened, fh, err := c.open(ctx, "open-create", courtesyFile, shareAccessBoth, openCreate)
	if err != nil {
		return err
	}
	if _, err := c.lock(ctx, "lock", fh, opened); err != nil {
		return err
	}
	if err := s.WaitLease(ctx); err != nil {
		return fmt.Errorf("nfswire: wait out the lease: %w", err)
	}
	o := c.sequenced(c.next())
	_, err = c.send(ctx, "sequence-after-lease", &o)

	return err
}

// The referral's share and the directory in it: on the reference a
// directory exported with refer=, on DittoFS an ordinary one.
const (
	referralShare = "wire-ref"
	referralDir   = "ref"
)

// op4GetAttr is GETATTR's operation code (RFC 7530 section 16.7), and
// fattr4FSLocations FATTR4_FS_LOCATIONS's bit, attribute 24, in a bitmap4 of one
// word (RFC 7530 section 5.7).
const (
	op4GetAttr           = 9
	fattr4FSLocations    = 1 << 24
	fattr4LocationsWords = 1
)

// referral asks for the fs_locations of a directory a server may refer
// elsewhere: PUTROOTFH, LOOKUP of the referral's share and of the
// directory, and GETATTR of fs_locations alone, at minor version 0. No
// GETFH follows the LOOKUP, which RFC 7530 section 8.7.1 answers
// NFS4ERR_MOVED in a referral, and the mask holds fs_locations alone,
// which section 8.3.1 serves in an absent file system, so the location is
// the only answer that differs.
var referral = script{
	name:   "referral",
	areas:  []string{"attributes"},
	labels: []string{"PUTROOTFH (24)", "LOOKUP (15)", "GETATTR (9)", "FS_Locations (24)"},
	run:    runReferral,
}

var _ = register(referral)

// runReferral sends the referral script over s.
func runReferral(ctx context.Context, s *session) error {
	var o ops
	o.op(op4PutRootFH)
	o.op(op4Lookup).String(referralShare)
	o.op(op4Lookup).String(referralDir)
	w := o.op(op4GetAttr)
	w.Uint32(fattr4LocationsWords)
	w.Uint32(fattr4FSLocations)
	_, _, err := compound(ctx, s, "getattr-fs-locations", minor0, &o)

	return err
}
