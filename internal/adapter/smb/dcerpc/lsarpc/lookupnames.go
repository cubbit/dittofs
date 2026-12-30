package lsarpc

import (
	"context"
	"errors"
	"strings"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	mostNames = 1000 // the most names a lookup takes (MS-LSAT 3.1.4.6)
	stringLen = 8    // an RPC_UNICODE_STRING: its two lengths and its pointer

	// isolatedLocal has a name with no domain searched among the installation's
	// accounts alone, and a user principal name nowhere (MS-LSAT 3.1.4.5).
	isolatedLocal = 0x80000000
)

// lookupNames3Request is LookupNames3's (MS-LSAT 3.1.4.6).
type lookupNames3Request struct {
	lookups
	names []string
}

func (m *lookupNames3Request) DecodeWire(b []byte, _ core.Version) (int, error) {
	r := dcerpc.NewReader(b)
	m.handle.decode(r)
	entries := r.Uint32()
	if entries > mostNames {
		return r.Len(), errMany
	}
	type counted struct {
		length  uint16
		present bool
	}
	strs := make([]counted, r.Count(stringLen))
	if r.Err() == nil && len(strs) != int(entries) {
		return r.Len(), errArray
	}
	for i := range strs {
		strs[i].length = r.Uint16()
		most := r.Uint16()
		strs[i].present = r.Pointer()
		m.invalid = m.invalid || strs[i].length > most
	}
	m.names = make([]string, len(strs))
	for i, s := range strs {
		if s.present {
			m.names[i] = r.Chars()
		}
		m.invalid = m.invalid || dcerpc.CharsLen(m.names[i]) != int(s.length)
	}
	err := m.tail(r, true)
	return r.Len(), err
}

type lookupNames3Reply struct{ lookupReply }

// EncodeWire writes an unknown name's SID as null (MS-LSAT 3.1.4.5).
func (m *lookupNames3Reply) EncodeWire(_ core.Version, out *resources.Buf) error {
	m.encode(out, func(w *dcerpc.Writer, e entry) {
		w.Pointer(e.use != typeUnknown)
		w.Uint32(uint32(e.domain)) //nolint:gosec // -1 is all ones on the wire
		w.Uint32(0)                // the flags: found by its own name, in no forest trusted (MS-LSAT 2.2.25)
	}, func(w *dcerpc.Writer, e entry) {
		if e.use != typeUnknown {
			writeSID(w, e.sid)
		}
	})
	return nil
}

// lookupNames3 answers the SIDs of q's names. One no principal has fails no
// other.
func (s service) lookupNames3(ctx context.Context, r *core.Request, q lookupNames3Request) (lookupNames3Reply, error) {
	if status, err := q.refused(r.State.(*policy)); status != statusSuccess || err != nil {
		return lookupNames3Reply{lookupReply{status: status}}, err
	}
	var reply lookupReply
	var own *vfs.ServerNames // asked once, by the first name with no domain
	for _, name := range q.names {
		if own == nil && !strings.Contains(name, `\`) {
			names, err := s.svc.ServerNames(ctx)
			if err != nil {
				return lookupNames3Reply{reply.ended(err)}, nil
			}
			own = &names
		}
		a, err := s.numbered(ctx, r, qualify(name, own, q.options&isolatedLocal != 0))
		if err := reply.add(a, err, ""); err != nil {
			return lookupNames3Reply{reply.ended(err)}, nil
		}
	}
	return lookupNames3Reply{reply.ended(nil)}, nil
}

// qualify is the qualified names that name is looked up as, in their order: its
// own where it has a domain, and none where a part of it is empty.
//
// decision: a name with no domain is the installation's before it is the
// directory's, the order MS-LSAT 2.2.16 gives a server that is no controller.
// Overturned if a client is found that expects the directory's account.
func qualify(name string, own *vfs.ServerNames, local bool) []string {
	if domain, account, ok := strings.Cut(name, `\`); ok {
		if domain == "" || account == "" {
			return nil
		}
		return []string{name}
	}
	if name == "" || local && strings.Contains(name, "@") {
		return nil
	}
	as := []string{own.Computer + `\` + name}
	if own.Joined && !local {
		as = append(as, own.Domain+`\`+name)
	}
	return as
}

// numbered is the account the first of names that has one does, with its SID.
//
// decision: a principal that is found and has no name, as one of the directory's
// has while the installation has another of its name, is answered under the domain
// it was asked in, since its SID is known. Its SID is still answered with no name
// (RFC 18 §4.1). Overturned if a client is found that needs the two to agree.
func (s service) numbered(ctx context.Context, r *core.Request, names []string) (account, error) {
	if len(names) == 0 {
		return account{}, vfs.ErrUnknownPrincipal
	}
	asks := make([]vfs.Spelling, len(names))
	for i, name := range names {
		asks[i] = vfs.Spelling{Scheme: vfs.SchemeQualified, Text: name}
	}
	p, by, err := s.find(ctx, r, asks...)
	if err != nil {
		return account{}, err
	}
	sp, err := s.svc.Spell(ctx, p, vfs.SchemeSID)
	if err != nil {
		return account{}, err
	}
	a, err := s.describe(ctx, p, sp.SID)
	if errors.Is(err, vfs.ErrUnknownPrincipal) {
		a.domain, _, _ = strings.Cut(by.Text, `\`)
		return a, nil
	}
	return a, err
}
