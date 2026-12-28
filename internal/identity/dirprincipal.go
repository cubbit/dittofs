package identity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/identity/idmap"
	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// remappedSpec counts the directory principals minted with an allocated uid
// or gid in place of the one their ID source gives: an entry's uidNumber or
// gidNumber, or a formula ID, that is 0 or 65534, which root and anonymous
// hold as uids and their groups as gids, or one another principal already
// holds; or a formula ID its slice key could not give, in collision or past the
// helper slices.
var remappedSpec = metrics.Spec{
	Name:   "identity_mints_remapped_total",
	Help:   "Directory principals minted with an allocated uid or gid in place of the entry's or the formula ID, reserved, held, in collision or past the helper slices, by kind.",
	Labels: []string{"kind"},
}

// skippedSpec counts the groups of a directory user's closure left unminted
// because their SID is not an account of the directory's domain, by reason:
// builtin for S-1-5-32, other_domain for any other.
var skippedSpec = metrics.Spec{
	Name:   "identity_directory_groups_skipped_total",
	Help:   "Groups of a directory user's closure not minted, their SID not of the directory's domain, by reason.",
	Labels: []string{"reason"},
}

// directoryBound is how long one lookup's or sign-in's identity work may
// take: its directory queries and its mints, and for a pass-through sign-in
// its wait for a secure channel slot and its call to the domain controller
// (RFC 18 §5.1). Each opens it once through directory.Bounded on the injected
// clock, so every query, mint, wait and call below it inherits one deadline,
// and each fails ErrUnavailable once it ends.
//
// decision: the bound is one deadline per lookup or sign-in, not a budget
// split between its steps: a slow directory or controller may spend the whole
// 20 seconds on whichever step it slows, each query still under its own
// 5-second timeout and the controller call under its own 5-second bound.
// Overturned if a later step, such as the mint or the controller call, must
// be kept time an earlier slow one would use.
const directoryBound = 20 * time.Second

// errDirectoryBound ends a lookup or sign-in, the controller call included,
// that ran past directoryBound.
var errDirectoryBound = errors.New("identity: the identity work ran past its 20-second bound")

// inDomain reports whether the binary SID value is an account of domain's:
// domain's SID with one RID more.
func inDomain(domain, value []byte) bool {
	v, _, err := sid.DecodeSID(value)
	return err == nil && bytes.Equal(directory.WithRID(domain, v.RID()), value)
}

// findDirectorySID is Find of the binary SID value no principal holds: with
// mint, a SID of an ad directory's domain is asked of the directory and its
// holder minted; otherwise ErrUnknownPrincipal, as for an rfc2307 directory,
// which routes no SID.
func (s *Server) findDirectorySID(ctx context.Context, st *State, value []byte, mint bool) (entity.Principal, error) {
	// decision: a lookup without FindOpts.Mint never mints, and so asks the
	// directory nothing: lsarpc runs on IPC$, which an anonymous session
	// reaches, so minting there would let a caller that proved nothing write
	// one record per directory account (RFC 18 §4.4), and an answer it could
	// not mint would be ErrUnknownPrincipal anyway. Overturned if an
	// anonymous client is shown to need a stable principal for a SID it only
	// reads.
	if !mint || st == nil || st.Directory == nil || !st.Directory.IsAD() {
		return entity.Principal{}, vfserr.ErrUnknownPrincipal
	}
	if st.dir == nil {
		return entity.Principal{}, fmt.Errorf("%w: identity: no directory", vfserr.ErrUnavailable)
	}
	ctx, cancel := directory.Bounded(ctx, s.deps.Clock, directoryBound, errDirectoryBound)
	defer cancel()
	domain, err := st.dir.domainSID(ctx)
	if err != nil {
		return entity.Principal{}, err
	}
	if !inDomain(domain, value) {
		return entity.Principal{}, vfserr.ErrUnknownPrincipal // another domain's
	}
	e, queried, err := st.dir.lookupEntry(ctx, directory.BySID, value, st.Settings.DirectoryStaleGrace, false)
	if err != nil {
		return entity.Principal{}, err
	}
	if !e.found {
		return entity.Principal{}, vfserr.ErrUnknownPrincipal
	}
	return s.dirPrincipal(ctx, st, e.ans, queried, true, nil)
}

// findDirectoryName is the principal holding the dir spelling of the entry
// the directory holds under name, asked under each of keys in turn until one
// answers, minted with mint.
func (s *Server) findDirectoryName(ctx context.Context, st *State, name string, mint bool, keys ...directory.Key) (entity.Principal, error) {
	ctx, cancel := directory.Bounded(ctx, s.deps.Clock, directoryBound, errDirectoryBound)
	defer cancel()
	if st == nil || st.dir == nil {
		return entity.Principal{}, fmt.Errorf("%w: identity: no directory", vfserr.ErrUnavailable)
	}
	for _, k := range keys {
		e, queried, err := st.dir.lookupEntry(ctx, k, []byte(name), st.Settings.DirectoryStaleGrace, false)
		if err != nil {
			return entity.Principal{}, err
		}
		if e.found {
			return s.dirPrincipal(ctx, st, e.ans, queried, mint, nil)
		}
	}
	return entity.Principal{}, vfserr.ErrUnknownPrincipal
}

// byKerberosName is RFC 18 §4.2's step 3, under st, the State the ticket was
// verified under: a Kerberos name in the directory's realm, the realm
// compared as the KDC spells it, maps to the entry the directory holds under
// its user part, and then to the principal holding that entry's dir spelling,
// never to one found by name alone. A user part with a service component
// matches nothing, and neither, without asking the directory, does a machine
// account's name, which ends in $ (RFC 18 §2.4).
func (s *Server) byKerberosName(ctx context.Context, st *State, user, realm string, mint bool) (entity.Principal, error) {
	if st == nil || st.Directory == nil || realm != st.Directory.Realm || user == "" || strings.Contains(user, "/") || strings.HasSuffix(user, "$") {
		return entity.Principal{}, vfserr.ErrUnknownPrincipal
	}
	return s.findDirectoryName(ctx, st, user, mint, directory.ByUserName)
}

// KerberosLinkSID is the SID a krb link for name, user@REALM, is written
// for: the SID of the user entry the directory holds under the user part,
// asked fresh only, never served stale (RFC 18 §4.2). It fails
// ErrUnavailable when no fresh answer can be had and ErrUnknownPrincipal
// when the directory holds no such entry, the entry is a computer account's,
// or the user part names a service or ends in $, a machine account's (RFC 18
// §2.4); a name in another realm, the realm
// compared case and all, and an entry with no SID give the zero SID, and
// nothing is minted.
func (s *Server) KerberosLinkSID(ctx context.Context, name string) (sid.SID, error) {
	i := strings.LastIndexByte(name, '@')
	if i <= 0 {
		return sid.SID{}, fmt.Errorf("%w: a Kerberos name is user@REALM", vfserr.ErrInvalid)
	}
	user, realm := name[:i], name[i+1:]
	st := s.state.Load()
	if st == nil {
		return sid.SID{}, fmt.Errorf("%w: no State applied", vfserr.ErrUnavailable)
	}
	if st.Directory == nil || realm != st.Directory.Realm {
		return sid.SID{}, nil
	}
	if strings.Contains(user, "/") || strings.HasSuffix(user, "$") {
		return sid.SID{}, vfserr.ErrUnknownPrincipal
	}
	ctx, cancel := directory.Bounded(ctx, s.deps.Clock, directoryBound, errDirectoryBound)
	defer cancel()
	a, ok, err := st.dirLookup(ctx, directory.ByUserName, []byte(user), true)
	if err != nil {
		return sid.SID{}, err
	}
	// The entry's own flag refuses a computer account the $ check above
	// misses: one AD finds under a spelling of its name without the $.
	if !ok || a.Computer {
		return sid.SID{}, vfserr.ErrUnknownPrincipal
	}
	if a.SID == nil {
		return sid.SID{}, nil
	}
	v, err := decodeSID(a.SID)
	if err != nil {
		return sid.SID{}, err
	}
	return *v, nil
}

// errUndecodableSID marks a SID the directory answered that does not decode.
var errUndecodableSID = errors.New("identity: the directory answered an undecodable SID")

// decodeSID decodes a directory's binary SID, refusing one with trailing
// bytes, which Find would re-encode without them and miss.
func decodeSID(b []byte) (*sid.SID, error) {
	v, n, err := sid.DecodeSID(b)
	if err == nil && n != len(b) {
		err = fmt.Errorf("%d trailing bytes", len(b)-n)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w: %w", vfserr.ErrUnavailable, errUndecodableSID, err)
	}
	return v, nil
}

// byDir is the principal holding the dir spelling id, ErrUnknownPrincipal
// for none, and ErrUnavailable for a store failure.
func (s *Server) byDir(ctx context.Context, id []byte) (entity.Principal, error) {
	p, err := found(s.deps.Store.Principals().ByProtocolID(ctx, entity.ProtocolID{Scheme: entity.SchemeDir, Value: string(id)}))
	if err != nil && !errors.Is(err, vfserr.ErrUnknownPrincipal) {
		err = fmt.Errorf("%w: %w", vfserr.ErrUnavailable, err)
	}
	return p, err
}

// markedDir reports whether a principal marked deleted, its deletion still
// running, holds the dir spelling id; a store failure is ErrUnavailable.
func (s *Server) markedDir(ctx context.Context, id []byte) (bool, error) {
	marked, err := s.deps.Store.Principals().Marked(ctx, entity.ProtocolID{Scheme: entity.SchemeDir, Value: string(id)})
	if err != nil {
		err = fmt.Errorf("%w: %w", vfserr.ErrUnavailable, err)
	}
	return marked, err
}

// dirPrincipal is the principal holding a's dir spelling. With none and mint
// set, a is minted through the mint path, a user with every group of its
// closure that is not yet minted, in one batch; without mint it is
// ErrUnknownPrincipal. A machine's account is never minted (RFC 18 §2.4), nor
// an ad entry whose SID is not an account of the directory's domain, such as
// a builtin group, whose SID spells a well-known principal (§4.4), nor an
// entry whose principal is marked deleted while its deletion runs (§3.7):
// such a user is ErrUnknownPrincipal, and such a group is left out. A record
// already minted is refreshed only from an answer a query of this lookup
// gave, queried for a's own; see refreshable. With ch, a Claimed caller's
// lookup, the closure query is charged to its lookup cap and the batch to
// the node's mint cap (see mintDir).
func (s *Server) dirPrincipal(ctx context.Context, st *State, a directory.Answer, queried, mint bool, ch *charges) (entity.Principal, error) {
	if len(a.EntryID) == 0 {
		return entity.Principal{}, fmt.Errorf("%w: identity: the directory answered an entry with no ID", vfserr.ErrUnavailable)
	}
	p, err := s.byDir(ctx, a.EntryID)
	// decision: a lookup without mint never refreshes the record it finds,
	// so a call that proved nothing, such as lsarpc on IPC$, writes nothing,
	// as it mints nothing. Its answer still binds; a later lookup with mint
	// settles the name. Overturned if a stale name is seen to outlive the
	// sign-ins that would refresh it.
	if err == nil && mint {
		if !queried {
			return p, nil
		}
		return p, s.refresh(ctx, st, []dirBound{{p, a}})
	}
	if !mint || !errors.Is(err, vfserr.ErrUnknownPrincipal) {
		return p, err
	}
	if a.Computer {
		return entity.Principal{}, vfserr.ErrUnknownPrincipal
	}
	var domain []byte
	if st.Directory.IsAD() {
		if domain, err = st.dir.domainSID(ctx); err != nil {
			return entity.Principal{}, err
		}
		if a.SID != nil && !inDomain(domain, a.SID) {
			return entity.Principal{}, vfserr.ErrUnknownPrincipal
		}
	}
	entries := []directory.Answer{a}
	groupsQueried := false
	if !a.Group {
		g, q, err := st.dir.groupsOf(ctx, a, st.Settings.DirectoryStaleGrace, ch.lookupFn())
		if err != nil {
			return entity.Principal{}, err
		}
		groupsQueried = q
		entries = append(entries, s.mintableGroups(domain, g.groups)...)
	}
	ps, bound, err := s.mintDir(ctx, st, entries, true, ch)
	if err != nil {
		return entity.Principal{}, err
	}
	refresh := refreshable(ps, entries, bound, func(i int) bool { return i == 0 && queried || i > 0 && groupsQueried })
	if err := s.refresh(ctx, st, refresh); err != nil {
		return entity.Principal{}, err
	}
	return ps[0], nil
}

// refreshable is the principals of bound, indexes into entries already
// minted, whose answer queried says a query of this call gave, each with its
// answer: what a refresh may rename from.
//
// decision: a record is refreshed only from an answer a query of this call
// sent or joined, never from one the cache held, fresh or stale. The cache
// keeps one answer per question, so an answer under one key can be older than
// one under another that already renamed the record, and refreshing from it
// would rename the record back, raising the principals generation at every
// call until the older answer expires. RFC 18 §5.1 has a stale answer not
// count as an answer, and a cached one is no newer. The cost is that a
// rename waits for the next query of its entry, at most the TTL. A queried
// answer can still be older than the one that last wrote the record: a
// query sent before the directory's rename and answered after a lookup by
// the new name renamed the record, or one a lagging replica gives, renames
// it back, once per such race, since the calls after it read the cache; the
// next query of the entry heals it, within the TTL. Overturned if that flip
// is seen to matter, which keeping on the record the time of the answer that
// last wrote it, and skipping an older one, would close at the cost of a
// record field.
func refreshable(ps []entity.Principal, entries []directory.Answer, bound []int, queried func(int) bool) []dirBound {
	var out []dirBound
	for _, i := range bound {
		if queried(i) {
			out = append(out, dirBound{ps[i], entries[i]})
		}
	}
	return out
}

// mintableGroups is the groups of a closure a mint may mint: each held by an
// entry, and of domain's, the directory's domain SID, when it is an ad
// directory's; a group of another domain is skipped and counted.
func (s *Server) mintableGroups(domain []byte, groups []directory.Answer) []directory.Answer {
	var out []directory.Answer
	for _, g := range groups {
		// decision: a group tokenGroups names but no entry holds is not
		// minted: with no entry ID it has no dir spelling, so no later
		// answer could find or rename it. With no principal its SID maps
		// to nothing at resolution, so it is in no caller's groups and no
		// ACL entry can name it, to grant or to deny. Overturned if such a
		// SID must own files or be named by an ACL.
		if len(g.EntryID) == 0 {
			continue
		}
		// decision: an rfc2307 directory's groups are not held to a
		// domain, since its record names none and it routes no SID;
		// overturned if one is found holding a well-known SID.
		if domain != nil && g.SID != nil && !inDomain(domain, g.SID) {
			reason := "other_domain"
			if v, _, err := sid.DecodeSID(g.SID); err == nil && strings.HasPrefix(sid.FormatSID(v), "S-1-5-32-") {
				reason = "builtin"
			}
			s.skipped.WithLabelValues(reason).Inc()
			continue
		}
		out = append(out, g)
	}
	return out
}

// mintDir is the principal holding each of entries' dir spellings, those not
// yet minted minted through the mint path in one batch; bound is the index
// of each entry whose principal was already minted, for the caller to
// refresh as its rule says. An entry
// listed twice is minted once. An entry whose principal is marked deleted,
// its deletion still running, is not minted anew: with first, the first entry
// so marked fails the call ErrUnknownPrincipal, and any other is answered the
// zero principal.
//
// With ch, the batch is charged to the node's mint cap, a record each. A
// batch that does not fit the cap's room loses its user, which is minted
// only with its whole closure, and keeps as many of its groups as fit, in
// the directory's order; the call then fails at the cap, having minted only
// those groups, so the user's next call finds them held and its batch
// smaller. Nothing records the shortfall: the user's next call asks the
// directory again, as for any uid no record holds.
func (s *Server) mintDir(ctx context.Context, st *State, entries []directory.Answer, first bool, ch *charges) (ps []entity.Principal, bound []int, err error) {
	type remap struct {
		p    entity.Principal
		why  remapReason
		id   uint32
		past pastRID
	}
	var remapped []remap
	var past map[uint32]uint32 // the past-table RIDs the batch written stored
	var pastSID string         // the domain SID the batch written was judged under
	// The State's plan may not hold the domain yet: its apply's read is still
	// running, or failed. Storing the SID first, the one the caller's closure
	// was read under, keeps the mint from allocating a number the formula
	// would give.
	if st.sssd() && st.dir != nil && st.Directory.IsAD() {
		domain, err := st.dir.domainSID(ctx)
		if err != nil {
			return nil, nil, err
		}
		if err := s.storeDomainSID(ctx, st.dir, domain); err != nil && !errors.Is(err, errNotDomainSID) {
			return nil, nil, err
		}
	}
	ps = make([]entity.Principal, len(entries))
	taken, short := 0, false // the records charged to the mint cap, and whether the batch was cut to fit
	var at int64             // when they were charged
	err = s.mint(ctx, func(ctx context.Context) (entity.MintBatch, int, error) {
		remapped, bound = remapped[:0], bound[:0]
		clear(ps)
		s.mintCap.refund(at, taken) // a run before this one charged a batch it did not write
		taken, short = 0, false
		judge, judged, err := s.judgeIDMap(ctx, st)
		if err != nil {
			return entity.MintBatch{}, 0, err
		}
		b := entity.MintBatch{Judged: judged}
		claimed := map[entity.ProtocolID]bool{} // the uids and gids this batch takes
		held := func(id entity.ProtocolID) (bool, error) {
			if claimed[id] {
				return true, nil
			}
			_, err := s.deps.Store.Principals().ByProtocolID(ctx, id)
			switch {
			case err == nil:
				return true, nil
			case merrs.IsNotFoundError(err):
				claimed[id] = true
				return false, nil
			}
			return false, fmt.Errorf("%w: %w", vfserr.ErrUnavailable, err)
		}
		firstOf := map[string]int{} // the index each entry ID is planned at, each planned once
		var pending []int           // the indexes of the entries this batch mints
		var dups [][2]int           // an entry repeated, and the index it was planned at
		for i, e := range entries {
			if j, ok := firstOf[string(e.EntryID)]; ok {
				dups = append(dups, [2]int{i, j})
				continue
			}
			firstOf[string(e.EntryID)] = i
			q, err := s.byDir(ctx, e.EntryID)
			switch {
			case err == nil:
				ps[i] = q
				bound = append(bound, i)
				continue
			case !errors.Is(err, vfserr.ErrUnknownPrincipal):
				return entity.MintBatch{}, 0, err
			}
			// A principal marked deleted is never minted anew: its user is
			// refused as an unknown name, and a group of its closure is left
			// out, until its deletion ends.
			switch marked, err := s.markedDir(ctx, e.EntryID); {
			case err != nil:
				return entity.MintBatch{}, 0, err
			case marked && i == 0 && first:
				return entity.MintBatch{}, 0, vfserr.ErrUnknownPrincipal
			case marked:
				continue
			}
			pending = append(pending, i)
		}
		// Every past-table key the batch records is in the plan before any
		// entry is judged, so an entry's key that one of them puts in
		// collision is judged so whichever comes first.
		for _, i := range pending {
			if _, _, pr := formulaNumber(judge, entries[i].SID); pr != (pastRID{}) {
				judge.addPastKey(pr)
			}
		}
		for _, i := range pending {
			e := entries[i]
			ids, alloc, why, from, pr, err := dirSpellings(e, judge, held)
			if err != nil {
				return entity.MintBatch{}, 0, err
			}
			var np entity.Principal
			if e.Group {
				np = entity.NewGroup()
				b.Groups = append(b.Groups, entity.MintGroup{Group: entity.Group{Principal: np, Name: e.Name, IDs: ids}, Alloc: alloc})
			} else {
				np = entity.NewUser()
				b.Users = append(b.Users, entity.MintUser{User: entity.User{Principal: np, Name: e.Name, IDs: ids, Email: e.Mail}, Alloc: alloc})
			}
			ps[i] = np
			if why != "" || pr != (pastRID{}) {
				remapped = append(remapped, remap{np, why, from, pr})
			}
		}
		for _, d := range dups {
			ps[d[0]] = ps[d[1]]
		}
		if n := len(b.Users) + len(b.Groups); ch != nil && n > 0 {
			taken, at = s.mintCap.take(s.deps.Clock.Now(), n)
			if taken < n {
				short = true
				b.Users = nil
				b.Groups = b.Groups[:min(taken, len(b.Groups))]
				s.mintCap.refund(at, taken-len(b.Groups))
				taken = len(b.Groups)
				remapped = slices.DeleteFunc(remapped, func(r remap) bool {
					return !slices.ContainsFunc(b.Groups, func(g entity.MintGroup) bool { return g.Group.Principal == r.p })
				})
			}
		}
		b.PastTable = nil
		for _, r := range remapped {
			if r.past != (pastRID{}) {
				if b.PastTable == nil {
					b.PastTable = map[uint32]uint32{}
				}
				b.PastTable[r.past.k] = max(b.PastTable[r.past.k], r.past.rid)
			}
		}
		past, pastSID = b.PastTable, judge.idMap.DomainSID
		return b, len(bound), nil
	})
	if err != nil {
		s.mintCap.refund(at, taken)
		return nil, nil, err
	}
	if s.pastRaise != nil {
		s.pastRaise()
	}
	s.raisePastTable(pastSID, past)
	for _, r := range remapped {
		if r.why == "" {
			continue
		}
		s.remapped.WithLabelValues(r.p.Kind.String()).Inc()
		s.logger.WarnContext(ctx, "identity: directory principal minted with an allocated ID in place of the entry's number or its formula ID",
			"kind", r.p.Kind.String(), "principal", r.p.ID.String(), "reason", string(r.why), "id", r.id)
	}
	if short {
		return nil, nil, capRefusal(errMintCap)
	}
	return ps, bound, nil
}

// remapReason is why a directory principal was minted with an allocated
// number in place of the one its ID source gives; empty when it was not, or
// when the source gives none to replace.
type remapReason string

const (
	remapHeld      remapReason = "held"       // the entry's or the formula's number is 0, 65534, 4294967295 or another principal's
	remapCollision remapReason = "collision"  // the RID's slice key is in collision
	remapPastTable remapReason = "past_table" // the RID lies past the helper slices
	remapNotDomain remapReason = "not_domain" // the directory's SID is not a domain SID
)

// pastRID is a RID of the directory's domain past the helper slices and its
// k; zero for none.
type pastRID struct{ k, rid uint32 }

// dirSpellings is the spellings a's record is minted with under st and what
// the mint allocates: the entry's ID; its SID, or a RID for none; and its
// number, a uid for a user and a gid for a group, from st's ID source, else
// allocated. Under attributes the number is the entry's uidNumber or
// gidNumber; under sssd it is the formula's ID of the entry's SID, when it is
// of the directory's domain and its slice key is in no collision. A number
// that is 0 or 65534, which root and anonymous hold as uids and their groups as
// gids (RFC 18 §2.3, §4.3), 4294967295, or one held reports another principal
// holds, is allocated too. why is the reason an allocated number replaced one
// the source gave or could not give (RFC 18 §4.7), with from the replaced
// number; past is the entry's RID when it lies past the helper slices.
//
// decision: a uidNumber, gidNumber or formula ID another principal already
// holds is replaced by an allocated one, as 0 and 65534 are, rather than
// failing the mint: the user and its groups go in one batch, so one group
// clashing with a local gid would otherwise refuse every member's mint on
// every sign-in, reading as an outage. Overturned if a deployment needs the
// directory's numbers kept exactly, which would need the clash refused for
// that entry alone.
func dirSpellings(a directory.Answer, st *State, held func(entity.ProtocolID) (bool, error)) (ids entity.ProtocolIDs, alloc entity.Alloc, why remapReason, from uint32, past pastRID, err error) {
	ids = entity.ProtocolIDs{{Scheme: entity.SchemeDir, Value: string(a.EntryID)}}
	var v *sid.SID
	if a.SID == nil {
		alloc.RID = true
	} else {
		if v, err = decodeSID(a.SID); err != nil {
			return nil, alloc, "", 0, pastRID{}, err
		}
		ids = append(ids, entity.ProtocolID{Scheme: entity.SchemeSID, Value: string(a.SID)})
	}
	scheme := entity.SchemeUID
	if a.Group {
		scheme = entity.SchemeGID
	}
	var num *uint32
	switch {
	case !st.sssd():
		num = a.UID
		if a.Group {
			num = a.GID
		}
	case v != nil:
		num, why, past = formulaNumber(st, a.SID)
	}
	if num != nil {
		from = *num
		if _, reserved := reservedIDs[*num]; !reserved && *num != entity.NoID {
			id := entity.ProtocolID{Scheme: scheme, Value: strconv.FormatUint(uint64(*num), 10)}
			taken, err := held(id)
			if err != nil {
				return nil, alloc, "", 0, pastRID{}, err
			}
			if !taken {
				return append(ids, id), alloc, "", 0, past, nil
			}
		}
		why = remapHeld
	}
	alloc.Range = st.Settings.IDRange
	alloc.UID, alloc.GID = !a.Group, a.Group
	return ids, alloc, why, from, past, nil
}

// formulaNumber is the formula ID st's plan gives the binary SID b, or nil
// with the reason a mint counts for none: a key in collision, or a RID past
// the helper slices, which past then names, or a directory whose SID is not
// a domain SID. A SID of another domain, or one SSSD maps no domain of, gets
// none and no reason.
func formulaNumber(st *State, b []byte) (*uint32, remapReason, pastRID) {
	if st.dirSIDNotDomain() {
		return nil, remapNotDomain, pastRID{}
	}
	n, rid, miss := st.plan.IDOfSID(b)
	switch miss {
	case idmap.MissNone:
		return &n, "", pastRID{}
	case idmap.MissCollision:
		return nil, remapCollision, pastRID{}
	case idmap.MissPastSecondary:
		// k is at most the RID, since range_size is at least 1, so it fits.
		if k := uint64(rid) / st.Settings.IDSource.RangeSize; k <= math.MaxUint32 {
			return nil, remapPastTable, pastRID{k: uint32(k), rid: rid}
		}
	}
	return nil, "", pastRID{}
}

// judgeIDMap is st with the IDMap record the store holds now and the plan it
// gives, which a mint run judges each number against, and that record, which
// its batch carries as Judged so the commit is refused if the record changed;
// st and no record under attributes.
func (s *Server) judgeIDMap(ctx context.Context, st *State) (*State, *entity.IDMap, error) {
	if !st.sssd() {
		return st, nil, nil
	}
	in, err := s.deps.Store.Installation(ctx)
	if err != nil {
		return nil, nil, unavailable(err)
	}
	j := *st
	j.idMap, j.plan = in.IDMap, idmap.SourcePlan(st.Settings.IDSource, in.IDMap.DomainSID, in.IDMap.PastTable)
	return &j, &in.IDMap, nil
}

// addPastKey adds pr's k to st's past table, and its plan, when it is a new
// key, so an entry judged after it in one batch meets the key as the record
// will hold it.
func (st *State) addPastKey(pr pastRID) {
	if pr == (pastRID{}) {
		return
	}
	if _, ok := st.idMap.PastTable[pr.k]; ok {
		return
	}
	past := maps.Clone(st.idMap.PastTable)
	if past == nil {
		past = map[uint32]uint32{}
	}
	past[pr.k] = pr.rid
	st.idMap.PastTable = past
	st.plan = idmap.SourcePlan(st.Settings.IDSource, st.idMap.DomainSID, past)
}
