package lsarpc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// levelWorkstation is LsapLookupWksta, the one lookup level served: the
// installation's accounts, then the directory's (MS-LSAT 2.2.16).
const levelWorkstation = 1

// The types of an account (MS-LSAT 2.2.13), which has none for a computer's: it
// is a user's.
const (
	typeUser    = 1
	typeGroup   = 2
	typeUnknown = 8
)

// noDomain is the domain index of an entry with none.
const noDomain = -1

const (
	pointerLen = 4 // a pointer's referent ID

	// A SID (MS-DTYP 2.4.2.3).
	sidFixed       = 8 // its revision, its count of sub-authorities and its authority
	authorityAt    = 2
	subLen         = 4
	mostSubs       = 15
	sidRevision    = 1
	decimalMost    = 1<<32 - 1 // past it an authority is written in hexadecimal (MS-DTYP 2.4.2.1)
	authorityWidth = 8         // the bits of each of its bytes
)

var (
	errMany    = errors.New("lsarpc: more entries than a lookup takes")
	errArray   = errors.New("lsarpc: an array that is not as long as its count")
	errAnswers = errors.New("lsarpc: a lookup asked with answers in it")
)

// readSID reads a SID, and reports whether it is a valid one.
func readSID(r *dcerpc.Reader) (sid vfs.SID, valid bool) {
	n := r.Count(subLen)
	fixed := r.Bytes(sidFixed)
	if r.Err() != nil {
		return vfs.SID{}, false
	}
	sid.Revision, sid.SubAuthorityCount = fixed[0], fixed[1]
	copy(sid.IdentifierAuthority[:], fixed[authorityAt:])
	sid.SubAuthorities = make([]uint32, n)
	for i := range sid.SubAuthorities {
		sid.SubAuthorities[i] = r.Uint32()
	}
	return sid, sid.Revision == sidRevision && int(sid.SubAuthorityCount) == n && n <= mostSubs
}

func writeSID(w *dcerpc.Writer, sid vfs.SID) {
	w.Count(len(sid.SubAuthorities))
	w.Bytes(sid.Revision, sid.SubAuthorityCount)
	w.Bytes(sid.IdentifierAuthority[:]...)
	for _, s := range sid.SubAuthorities {
		w.Uint32(s)
	}
}

// text spells sid as MS-DTYP 2.4.2.1 does.
func text(sid vfs.SID) string {
	var authority uint64
	for _, b := range sid.IdentifierAuthority {
		authority = authority<<authorityWidth | uint64(b)
	}
	var s strings.Builder
	if authority > decimalMost {
		fmt.Fprintf(&s, "S-%d-0x%012x", sid.Revision, authority)
	} else {
		fmt.Fprintf(&s, "S-%d-%d", sid.Revision, authority)
	}
	for _, sub := range sid.SubAuthorities {
		fmt.Fprintf(&s, "-%d", sub)
	}
	return s.String()
}

// domainOf is the SID of the domain sid is an account of: sid less its last part.
func domainOf(sid vfs.SID) vfs.SID {
	n := max(len(sid.SubAuthorities)-1, 0)
	sid.SubAuthorityCount, sid.SubAuthorities = uint8(n), sid.SubAuthorities[:n] //nolint:gosec // below a uint8's count
	return sid
}

// domain is one the entries of a reply refer to, by its place among them.
type domain struct {
	name string
	sid  vfs.SID
}

// lookups is what every lookup asks beside the names or the SIDs.
type lookups struct {
	handle  handle
	invalid bool // an entry of the arguments is not one a lookup may hold
	level   uint16
	options uint32
}

// tail reads the arguments after what is looked up: the array the answers are to
// fill, the level, the count of those mapped, which is ignored, and, where ex,
// the options and the client's revision.
//
// decision: a request that holds answers is refused as malformed, though they
// are to be ignored: they would mean nothing, and no client is known to send
// any. Overturned by one that does.
func (m *lookups) tail(r *dcerpc.Reader, ex bool) error {
	r.Uint32() // how many answers
	if r.Pointer() {
		return errAnswers
	}
	m.level = r.Uint16()
	r.Uint32()
	if ex {
		m.options = r.Uint32()
		r.Uint32()
	}
	return r.Err()
}

// refused is the status that refuses a lookup on p, statusSuccess for none.
//
// decision: a name's lookup is refused at the levels a SID's is, those past the
// workstation's, which search the domains a controller knows. MS-LSAT 3.1.4.10
// says so of SIDs, and 3.1.4.6 of names neither way. Overturned by a client that
// asks this server for names at another level.
func (m *lookups) refused(p *policy) (uint32, error) {
	switch {
	case !p.holds(m.handle):
		return 0, errContext
	case p.granted&lookupNames == 0:
		return statusAccessDenied, nil
	case m.invalid, m.level != levelWorkstation:
		return statusInvalidParameter, nil
	}
	return statusSuccess, nil
}

// entry is the answer to one SID or name.
type entry struct {
	use    uint16
	name   string  // to a SID: the account's, or an unknown SID's text
	sid    vfs.SID // to a name: the account's
	domain int32
}

// lookupReply is what a lookup found, or why it did not run.
type lookupReply struct {
	domains []domain
	entries []entry
	mapped  uint32
	status  uint32
}

func (*lookupReply) MaxWire(core.Version) int { return 0 } // unused: the endpoint measures the encoded reply
func (m *lookupReply) IsZero() bool {
	return m.domains == nil && m.entries == nil && m.mapped|m.status == 0
}

// encode writes the reply, whose entries fields and then referent write.
//
// A refused call answers no domains and no entries (MS-LSAT 3.1.4.9).
func (m *lookupReply) encode(out *resources.Buf, fields, referent func(*dcerpc.Writer, entry)) error {
	w := dcerpc.NewWriter(out)
	ran := m.status == statusSuccess || m.status == statusSomeNotMapped || m.status == statusNoneMapped
	w.Pointer(ran)
	if ran {
		w.Count(len(m.domains))
		w.Pointer(len(m.domains) > 0)
		w.Count(len(m.domains)) // the most entries, which is ignored (MS-LSAT 2.2.12)
		if len(m.domains) > 0 {
			w.Count(len(m.domains))
			for _, d := range m.domains {
				writeString(w, d.name)
				w.Pointer(true)
			}
			for _, d := range m.domains {
				w.Chars(d.name)
				writeSID(w, d.sid)
			}
		}
	}
	w.Count(len(m.entries))
	w.Pointer(len(m.entries) > 0)
	if len(m.entries) > 0 {
		w.Count(len(m.entries))
		for _, e := range m.entries {
			// An enumeration of two bytes, and the two that align what follows.
			w.Uint32(uint32(e.use))
			fields(w, e)
		}
		for _, e := range m.entries {
			referent(w, e)
		}
	}
	w.Uint32(m.mapped)
	w.Uint32(m.status)
	return w.Err()
}

// add answers the next entry as the account name of the domain, or as unknown,
// spelled so, where err is that no principal is behind it. Any other err ends
// the call: a client keeps what it is told of an account it is told is unknown.
func (m *lookupReply) add(a account, err error, unknown string) error {
	if errors.Is(err, vfs.ErrUnknownPrincipal) {
		m.entries = append(m.entries, entry{use: typeUnknown, name: unknown, domain: noDomain})
		return nil
	}
	if err != nil {
		return err
	}
	d := domain{a.domain, domainOf(a.sid)}
	i := slices.IndexFunc(m.domains, func(o domain) bool { return o.name == d.name && o.sid.Equal(&d.sid) })
	if i < 0 {
		i = len(m.domains)
		m.domains = append(m.domains, d)
	}
	m.entries = append(m.entries, entry{use: a.use, name: a.name, sid: a.sid, domain: int32(i)}) //nolint:gosec // at most the entries of a request
	m.mapped++
	return nil
}

// ended is the reply once every entry is answered, or err ended it.
func (m *lookupReply) ended(err error) lookupReply {
	switch {
	case err != nil:
		return lookupReply{status: statusInternalError}
	case int(m.mapped) == len(m.entries):
		m.status = statusSuccess
	case m.mapped == 0:
		m.status = statusNoneMapped
	default:
		m.status = statusSomeNotMapped
	}
	return *m
}

// account is a principal as the replies show it.
type account struct {
	use          uint16
	domain, name string
	sid          vfs.SID
}

// describe spells p, whose SID is sid: ErrUnknownPrincipal, with the rest of the
// account, where it has no name.
func (s service) describe(ctx context.Context, p vfs.Principal, sid vfs.SID) (account, error) {
	a := account{use: typeUser, sid: sid}
	if p.IsGroup() {
		a.use = typeGroup
	}
	sp, err := s.svc.Spell(ctx, p, vfs.SchemeQualified)
	a.domain, a.name, _ = strings.Cut(sp.Text, `\`)
	return a, err
}

// find is the principal the first of asks that names one does, and that one. It
// is one lookup of the session's, however many it asks.
func (s service) find(ctx context.Context, r *core.Request, asks ...vfs.Spelling) (p vfs.Principal, by vfs.Spelling, err error) {
	err = r.State.(*policy).client.Lookup(func() error {
		err := error(vfs.ErrUnknownPrincipal)
		for _, by = range asks {
			if p, err = s.svc.Find(ctx, r.Call, by); !errors.Is(err, vfs.ErrUnknownPrincipal) {
				break
			}
		}
		return err
	})
	return p, by, err
}

// writeString writes an RPC_UNICODE_STRING (MS-DTYP 2.3.10), whose characters
// Chars writes as its referent.
func writeString(w *dcerpc.Writer, s string) {
	n := uint16(dcerpc.CharsLen(s)) //nolint:gosec // a principal's name, a domain's or a SID's text
	w.Uint16(n)
	w.Uint16(n)
	w.Pointer(true)
}
