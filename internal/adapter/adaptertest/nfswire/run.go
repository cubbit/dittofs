package nfswire

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
)

// The identity every script runs as: a neutral, fixed uid and gid, never the
// recording user's, so no capture holds a number that names the person whose
// host recorded it.
const (
	scriptUID = 4242
	scriptGID = 4242
)

// run runs the named script against a server's NFS listener at nfsAddr, with
// mountAddr for the MOUNT program when the two differ, and returns the steps
// the script sent, or the steps it reached and the error that stopped it.
// An unknown name fails before anything is dialed; a target it cannot reach
// fails naming that target; both clients are closed on return.
func run(ctx context.Context, nfsAddr, mountAddr netip.AddrPort, name string) ([]step, error) {
	return runWaiting(ctx, nfsAddr, mountAddr, name, nil)
}

// runWaiting is run with leaseWait as the session's lease wait, for a
// script that lets its client's lease run out.
func runWaiting(
	ctx context.Context,
	nfsAddr, mountAddr netip.AddrPort,
	name string,
	leaseWait func(context.Context) error,
) ([]step, error) {
	s, ok := scripts[name]
	if !ok {
		return nil, fmt.Errorf("nfswire: no script named %q", name)
	}

	nfsC, err := nfsclient.Dial(ctx, nfsAddr)
	if err != nil {
		return nil, fmt.Errorf("nfswire: dial the nfs target %s: %w", nfsAddr, err)
	}
	defer func() {
		_ = nfsC.Close()
	}()

	sess := &session{
		nfs:       nfsC,
		nfsAddr:   nfsAddr,
		mountAddr: mountAddr,
		cred:      nfsclient.AuthSys(scriptUID, scriptGID),
		leaseWait: leaseWait,
	}
	if mountAddr == nfsAddr {
		sess.mount = nfsC
	} else {
		mountC, err := nfsclient.Dial(ctx, mountAddr)
		if err != nil {
			return nil, fmt.Errorf("nfswire: dial the mount target %s: %w", mountAddr, err)
		}
		defer func() {
			_ = mountC.Close()
		}()
		sess.mount = mountC
	}

	if err := s.run(ctx, sess); err != nil {
		return sess.sent, err
	}

	return sess.sent, nil
}
