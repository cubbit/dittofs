package lsarpc

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// mostSIDs is the most SIDs a lookup takes (MS-LSAT 2.2.18).
const mostSIDs = 20480

// lookupSidsRequest is LookupSids's (MS-LSAT 3.1.4.11), and lookupSids2Request
// LookupSids2's (3.1.4.10), which ends with the options.
type (
	lookupSidsRequest struct {
		lookups
		sids []vfs.SID
	}
	lookupSids2Request struct{ lookupSidsRequest }
)

func (m *lookupSidsRequest) DecodeWire(b []byte, _ core.Version) (int, error) {
	return m.decode(b, false)
}
func (m *lookupSids2Request) DecodeWire(b []byte, _ core.Version) (int, error) {
	return m.decode(b, true)
}

func (m *lookupSidsRequest) decode(b []byte, ex bool) (int, error) {
	r := dcerpc.NewReader(b)
	m.handle.decode(r)
	entries := r.Uint32()
	if entries > mostSIDs {
		return r.Len(), errMany
	}
	if r.Pointer() {
		present := make([]bool, r.Count(pointerLen))
		if r.Err() == nil && len(present) != int(entries) {
			return r.Len(), errArray
		}
		for i := range present {
			present[i] = r.Pointer()
		}
		m.sids = make([]vfs.SID, 0, len(present))
		for _, ok := range present {
			var sid vfs.SID
			if ok {
				sid, ok = readSID(r)
			}
			m.invalid = m.invalid || !ok
			m.sids = append(m.sids, sid)
		}
	} else {
		m.invalid = entries != 0
	}
	err := m.tail(r, ex)
	return r.Len(), err
}

// lookupSidsReply is LookupSids's, and lookupSids2Reply LookupSids2's, whose
// entries have flags.
type (
	lookupSidsReply  struct{ lookupReply }
	lookupSids2Reply struct{ lookupReply }
)

func nameFields(w *dcerpc.Writer, e entry) {
	writeString(w, e.name)
	w.Uint32(uint32(e.domain)) //nolint:gosec // -1 is all ones on the wire
}

func nameReferent(w *dcerpc.Writer, e entry) { w.Chars(e.name) }

func (m *lookupSidsReply) EncodeWire(_ core.Version, out *resources.Buf) error {
	m.encode(out, nameFields, nameReferent)
	return nil
}

func (m *lookupSids2Reply) EncodeWire(_ core.Version, out *resources.Buf) error {
	m.encode(out, func(w *dcerpc.Writer, e entry) {
		nameFields(w, e)
		w.Uint32(0) // the flags: found by its own SID, in no forest trusted (MS-LSAT 2.2.21)
	}, nameReferent)
	return nil
}

func (s service) lookupSids(ctx context.Context, r *core.Request, q lookupSidsRequest) (lookupSidsReply, error) {
	reply, err := s.names(ctx, r, q)
	return lookupSidsReply{reply}, err
}

func (s service) lookupSids2(ctx context.Context, r *core.Request, q lookupSids2Request) (lookupSids2Reply, error) {
	reply, err := s.names(ctx, r, q.lookupSidsRequest)
	return lookupSids2Reply{reply}, err
}

// nullSID is the SID that names nobody, S-1-0-0, which is also what this server
// shows for an owner that has none.
var nullSID = vfs.SID{Revision: sidRevision, SubAuthorityCount: 1, SubAuthorities: []uint32{0}}

// names answers the names of q's SIDs. One no principal is behind is answered
// its own text, and fails no other.
//
// ponytail: the SIDs are looked up one after another, each that is not known here a
// query of its own to the directory. Look them up together, once the service
// takes a list, when a client's wait for a long one shows in a profile.
func (s service) names(ctx context.Context, r *core.Request, q lookupSidsRequest) (lookupReply, error) {
	if status, err := q.refused(r.State.(*policy)); status != statusSuccess || err != nil {
		return lookupReply{status: status}, err
	}
	var reply lookupReply
	for _, sid := range q.sids {
		a, err := s.named(ctx, r, sid)
		if err := reply.add(a, err, text(sid)); err != nil {
			return reply.ended(err), nil
		}
	}
	return reply.ended(nil), nil
}

func (s service) named(ctx context.Context, r *core.Request, sid vfs.SID) (account, error) {
	if sid.Equal(&nullSID) {
		return account{}, vfs.ErrUnknownPrincipal // nobody's, so not a lookup of the session's
	}
	p, _, err := s.find(ctx, r, vfs.Spelling{Scheme: vfs.SchemeSID, SID: sid})
	if err != nil {
		return account{}, err
	}
	return s.describe(ctx, p, sid)
}
