package nfswire

import (
	"context"
	"fmt"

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
// of a protocol's negotiable surface its calls cover, and a run over a
// session.
type script struct {
	name  string
	areas []string
	run   func(ctx context.Context, s *session) error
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
	nfs, mount *nfsclient.Client
	cred       nfsclient.Auth
	sent       []step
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
	c := s.nfs
	if prog == progMount {
		c = s.mount
	}

	reply, err := c.Do(
		ctx,
		nfsclient.Call{Prog: prog, Vers: vers, Proc: proc, Cred: s.cred, Args: args},
	)
	if err != nil {
		return nil, fmt.Errorf("nfswire: %s: %w", name, err)
	}

	if reply.Denied {
		if reply.Low != 0 || reply.High != 0 {
			return nil, fmt.Errorf(
				"nfswire: %s: the call is denied, RPC_MISMATCH, rpc versions %d..%d",
				name,
				reply.Low,
				reply.High,
			)
		}

		return nil, fmt.Errorf(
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

		return reply.Body, nil
	case acceptProgUnav:
		return nil, fmt.Errorf("nfswire: %s: the reply is PROG_UNAVAIL", name)
	case acceptProgMis:
		return nil, fmt.Errorf(
			"nfswire: %s: the reply is PROG_MISMATCH %d..%d", name, reply.Low, reply.High,
		)
	case acceptProcUnav:
		return nil, fmt.Errorf("nfswire: %s: the reply is PROC_UNAVAIL", name)
	case acceptGarbageArg:
		return nil, fmt.Errorf("nfswire: %s: the reply is GARBAGE_ARGS", name)
	default:
		return nil, fmt.Errorf("nfswire: %s: the reply's accept state is %d", name, reply.Stat)
	}
}
