package lsarpc

import (
	"context"
	"crypto/rand"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/resources"
)

// The rights to a policy (MS-LSAD 2.2.1.1.1, 2.2.1.1.2).
const (
	viewLocalInformation  = 0x00000001
	viewAuditInformation  = 0x00000002
	getPrivateInformation = 0x00000004
	lookupNames           = 0x00000800
	readControl           = 0x00020000
	maximumAllowed        = 0x02000000

	// Those a policy maps the generic rights to.
	rightsRead    = viewAuditInformation | getPrivateInformation | readControl
	rightsWrite   = 0x000207F8
	rightsExecute = viewLocalInformation | lookupNames | readControl
	rightsAll     = 0x000F0FFF
)

// generic is the generic rights and what each maps to (MS-LSAD 2.2.1.1.1).
var generic = []struct{ right, rights uint32 }{
	{0x80000000, rightsRead}, {0x40000000, rightsWrite}, {0x20000000, rightsExecute}, {0x10000000, rightsAll},
}

const (
	handleLen = 20 // a context handle: its attributes and a UUID (C706 14.2.16.6)
	uuidAt    = 4  // where its UUID begins
)

type handle [handleLen]byte

func (h *handle) decode(r *dcerpc.Reader) { copy(h[:], r.Bytes(handleLen)) }

// policy is a pipe's hold on the policy: its client, the one handle it has and
// the rights granted to it. The calls of a pipe run one at a time, so nothing
// guards it.
//
// ponytail: every open of the pipe is given the one handle, whose rights are
// all of theirs together, so an open that asked for fewer may use another's.
// Give each open a handle of its own, and bound them, when a call is served that
// needs more than the right to look up names.
type policy struct {
	client  dcerpc.Client
	handle  handle
	opens   int // those not closed; with none the handle names nothing
	granted uint32
}

// holds reports whether h is the pipe's handle and an open of it is left.
func (p *policy) holds(h handle) bool { return p.opens > 0 && h == p.handle }

// may is the rights the pipe's client may be granted: those to read the policy
// and to look up names, which Samba grants everyone.
//
// decision: a null session is not granted the right to look up names, since a
// caller with no credentials is not to learn the installation's accounts. A
// guest is. Overturned if a supported client is found to look names up on a null
// session.
func (p *policy) may() uint32 {
	may := uint32(rightsRead | rightsExecute)
	if p.client.Null {
		may &^= lookupNames
	}
	return may
}

// open grants a new open of the policy the rights desired.
func (p *policy) open(desired uint32) (handle, uint32) {
	if desired == 0 {
		return handle{}, statusInvalidParameter
	}
	most := desired&maximumAllowed != 0
	desired &^= maximumAllowed
	for _, g := range generic {
		if desired&g.right != 0 {
			desired = desired&^g.right | g.rights
		}
	}
	may := p.may()
	if desired&^may != 0 {
		return handle{}, statusAccessDenied
	}
	if most {
		desired = may
	}
	if p.opens == 0 {
		p.granted = 0
		_, _ = rand.Read(p.handle[uuidAt:]) // which never fails
	}
	p.opens++
	p.granted |= desired
	return p.handle, statusSuccess
}

var errAttributes = errors.New("lsarpc: an open with an object's name or security descriptor")

// openRequest is what every open of the policy asks.
type openRequest struct {
	root    bool // it names a root directory, and nothing after that was read
	desired uint32
}

// attributes reads the object attributes and the rights asked, which follow the
// system's name in each of the opens. The attributes change nothing, but for the
// root directory, which is to be null (MS-LSAD 3.1.4.4.1).
//
// decision: an open that carries an object's name or a security descriptor is
// refused as malformed, though both are to be ignored: no client is known to
// send either, whose layouts would be read for nothing. Overturned by one that
// does.
func (m *openRequest) attributes(r *dcerpc.Reader) error {
	r.Uint32() // the structure's length, which is ignored
	if m.root = r.Pointer(); m.root {
		return r.Err()
	}
	name := r.Pointer()
	r.Uint32() // its attributes
	descriptor := r.Pointer()
	quality := r.Pointer()
	if name || descriptor {
		return errAttributes
	}
	if quality { // SECURITY_QUALITY_OF_SERVICE
		r.Uint32() // its length
		r.Uint16() // the impersonation level
		const flagsLen = 2
		r.Bytes(flagsLen) // the tracking mode and whether it is effective only
	}
	m.desired = r.Uint32()
	return r.Err()
}

// openPolicyRequest is OpenPolicy's, whose system name is one character
// (MS-LSAD 3.1.4.4.2), and openPolicy2Request OpenPolicy2's, whose is a string.
type (
	openPolicyRequest  struct{ openRequest }
	openPolicy2Request struct{ openRequest }
)

func (m *openPolicyRequest) DecodeWire(b []byte, _ core.Version) (int, error) {
	r := dcerpc.NewReader(b)
	if r.Pointer() {
		r.Uint16()
	}
	err := m.attributes(r)
	return r.Len(), err
}

func (m *openPolicy2Request) DecodeWire(b []byte, _ core.Version) (int, error) {
	r := dcerpc.NewReader(b)
	r.ServerName()
	err := m.attributes(r)
	return r.Len(), err
}

// openReply is OpenPolicy's and OpenPolicy2's.
type openReply struct {
	handle handle
	status uint32
}

func (m *openReply) EncodeWire(_ core.Version, out *resources.Buf) error {
	w := dcerpc.NewWriter(out)
	m.write(w)
	return w.Err()
}

func (m *openReply) write(w *dcerpc.Writer) {
	w.Bytes(m.handle[:]...)
	w.Uint32(m.status)
}

func (*openReply) MaxWire(core.Version) int { return 0 } // unused: the endpoint measures the encoded reply
func (m *openReply) IsZero() bool           { return *m == openReply{} }

func (m openRequest) run(r *core.Request) openReply {
	if m.root {
		return openReply{status: statusInvalidParameter}
	}
	h, status := r.State.(*policy).open(m.desired)
	return openReply{handle: h, status: status}
}

func openPolicy(_ context.Context, r *core.Request, q openPolicyRequest) (openReply, error) {
	return q.run(r), nil
}

func openPolicy2(_ context.Context, r *core.Request, q openPolicy2Request) (openReply, error) {
	return q.run(r), nil
}

// revision is the one version of the revision information (MS-LSAD 2.2.2.7).
const revision = 1

type openPolicy3Request struct {
	openRequest
	version uint32
}

// DecodeWire reads the arguments up to a version with no arm, past which their
// layout is unknown and nothing is needed to refuse them.
func (m *openPolicy3Request) DecodeWire(b []byte, _ core.Version) (int, error) {
	r := dcerpc.NewReader(b)
	r.ServerName()
	if err := m.attributes(r); err != nil || m.root {
		return r.Len(), err
	}
	m.version = r.Uint32()
	if m.version == revision {
		r.Uint32() // the union's tag
		r.Uint32() // the client's revision, which is ignored
		r.Uint32() // its features, which are none
	}
	return r.Len(), r.Err()
}

type openPolicy3Reply struct{ openReply }

// EncodeWire says the server has none of the features the revision information
// names: each is of a call that is not served.
func (m *openPolicy3Reply) EncodeWire(_ core.Version, out *resources.Buf) error {
	w := dcerpc.NewWriter(out)
	w.Uint32(revision) // the version
	w.Uint32(revision) // the union's tag
	w.Uint32(revision) // the revision
	w.Uint32(0)        // the features
	m.write(w)
	return w.Err()
}

func openPolicy3(_ context.Context, r *core.Request, q openPolicy3Request) (openPolicy3Reply, error) {
	if q.version != revision && !q.root {
		return openPolicy3Reply{openReply{status: statusNotSupported}}, nil
	}
	return openPolicy3Reply{q.run(r)}, nil
}

type closeRequest struct{ handle handle }

func (m *closeRequest) DecodeWire(b []byte, _ core.Version) (int, error) {
	r := dcerpc.NewReader(b)
	m.handle.decode(r)
	return r.Len(), r.Err()
}

// closePolicy ends one open of the policy, and answers the null handle that says so.
//
// decision: a handle the pipe did not give is a fault, as it is to every call
// here and in Samba, not the STATUS_INVALID_HANDLE of MS-LSAD 3.1.4.9.4.
// Overturned by a client that tells the two apart.
func closePolicy(_ context.Context, r *core.Request, q closeRequest) (openReply, error) {
	p := r.State.(*policy)
	if !p.holds(q.handle) {
		return openReply{}, errContext
	}
	p.opens--
	return openReply{}, nil
}
