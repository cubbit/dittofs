package nfswire

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
)

// The accept states of an RPC reply (RFC 5531 section 9), spelled here and
// never taken from the nfs adapter's constants: the script lives to test
// this adapter against the manuals' numbers, so it shares none of their
// code.
const (
	acceptSuccess    = 0
	acceptProgUnav   = 1
	acceptProgMis    = 2
	acceptProcUnav   = 3
	acceptGarbageArg = 4
)

// script is one wire script, run by name against a target: a name, the areas
// of a protocol's negotiable surface its calls cover, the labels tshark
// gives the procedures and operations it sends (a status, procedure or
// opcode enum cut after its first NAME (n), as normalize.py cuts it), which
// every skeleton of its run must hold, and a run over a session.
type script struct {
	name   string
	areas  []string
	labels []string
	run    func(ctx context.Context, s *session) error
}

// procNull is procedure 0 of every program: NULL, whose argument and result
// are void (RFC 5531 section 9), answered by an empty body.
const procNull = 0

// scripts is every registered wire script by name. A script file holds no
// init: its registration is a package var's initialiser, and this map's
// initialisation points at the vars.
var scripts = map[string]script{}

// register puts s in scripts; the caller is a script file's var _.
func register(s script) struct{} {
	scripts[s.name] = s

	return struct{}{}
}

// session is one run of one script: its clients of the NFS and MOUNT
// programs' listeners and the credential every call carries, collecting the
// steps sent.
type session struct {
	nfs, mount         *nfsclient.Client
	nfsAddr, mountAddr netip.AddrPort
	cred               nfsclient.Auth
	sent               []step
	// leaseWait waits out the server's lease, as the runner's caller sets
	// it: the bytes a script sends are the same on either server, and only
	// the wait differs.
	leaseWait func(context.Context) error
}

// WaitLease waits until the server's lease on the session's client has
// run out, through the wait the runner's caller set; a run given none
// fails, naming the script's step that needed it.
func (s *session) WaitLease(ctx context.Context) error {
	if s.leaseWait == nil {
		return errors.New("nfswire: the script waits out a lease and the run sets no lease wait")
	}

	return s.leaseWait(ctx)
}

// step is one call a script sent: its name, program, version and procedure,
// and the accepted reply's body. It is what a test asserts, and what makes
// a script's shape diffable against the same script run elsewhere.
type step struct {
	name             string
	prog, vers, proc uint32
	body             []byte
}

// call sends one call of the program prog, version vers and procedure proc
// with args, against session's nfs client, or its mount client for MOUNT,
// under the session's credential, and records it as one step by name. A
// reply refused at the RPC layer is an error naming the step, since no reply
// body reaches a diff; a program status the body carries is left to the
// script to read.
func (s *session) call(
	ctx context.Context,
	name string,
	prog, vers, proc uint32,
	args []byte,
) ([]byte, error) {
	reply, err := s.send(
		ctx,
		name,
		nfsclient.Call{Prog: prog, Vers: vers, Proc: proc, Cred: s.cred, Args: args},
	)
	if err != nil {
		return nil, err
	}

	return reply.Body, nil
}

// send is call with the whole call given, its credential and verifier the
// caller's, and the whole accepted reply answered: a script that judges the
// verifier, as an AUTH_TLS probe's, reads it here.
func (s *session) send(ctx context.Context, name string, call nfsclient.Call) (nfsclient.Reply, error) {
	prog, vers, proc := call.Prog, call.Vers, call.Proc
	c := s.nfs
	if prog == progMount {
		c = s.mount
	}

	reply, err := c.Do(ctx, call)
	if err != nil {
		return reply, fmt.Errorf("nfswire: %s: %w", name, err)
	}

	if reply.Denied {
		if reply.Low != 0 || reply.High != 0 {
			return reply, fmt.Errorf(
				"nfswire: %s: the call is denied, RPC_MISMATCH, rpc versions %d..%d",
				name,
				reply.Low,
				reply.High,
			)
		}

		return reply, fmt.Errorf(
			"nfswire: %s: the call is denied, AUTH_ERROR, auth_stat %d",
			name,
			reply.Stat,
		)
	}

	switch reply.Stat {
	case acceptSuccess:
		s.sent = append(
			s.sent,
			step{name: name, prog: prog, vers: vers, proc: proc, body: reply.Body},
		)

		return reply, nil
	case acceptProgUnav:
		return reply, fmt.Errorf("nfswire: %s: the reply is PROG_UNAVAIL", name)
	case acceptProgMis:
		return reply, fmt.Errorf(
			"nfswire: %s: the reply is PROG_MISMATCH %d..%d", name, reply.Low, reply.High,
		)
	case acceptProcUnav:
		return reply, fmt.Errorf("nfswire: %s: the reply is PROC_UNAVAIL", name)
	case acceptGarbageArg:
		return reply, fmt.Errorf("nfswire: %s: the reply is GARBAGE_ARGS", name)
	default:
		return reply, fmt.Errorf("nfswire: %s: the reply's accept state is %d", name, reply.Stat)
	}
}
