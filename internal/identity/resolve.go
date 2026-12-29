package identity

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The reasons identity_resolution_refusals_total counts a refusal under.
const (
	reasonDisabled         = "disabled"
	reasonStoreUnavailable = "store_unavailable"
	reasonGroupCap         = "group_cap"
	reasonAnonymousMissing = "anonymous_missing"
	reasonNTLMOff          = "ntlm_off"
)

// groupCap is the most groups a caller may hold; one in more is refused.
//
// decision: a principal over the group cap is refused, not truncated. A
// truncated group list is a wrong answer that looks right, and it can drop
// the group a deny entry names. 1 024 sits at the SID limit of a
// directory-issued access token, so a real account rarely meets it.
//
// ponytail: the cap is a constant. Make it a setting, or per share, when a
// deployment shows accounts above it.
const groupCap = 1024

// refusal is a refusal counted under reason. It unwraps to the error the
// call answers.
type refusal struct {
	reason string
	err    error
}

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

// unavailable is a store error: never "no such principal", never anonymous
// or a default grant.
func unavailable(err error) error {
	return &refusal{reasonStoreUnavailable, fmt.Errorf("%w: %w", vfserr.ErrUnavailable, err)}
}

// noSpan stands in for the span of a resolution that opens none.
var noSpan = trace.SpanFromContext(context.Background())

// Resolve resolves id to the Caller it acts as on the share p governs,
// narrowed to read-only by narrowed. It is admission's resolution step: it
// keeps no table of callers, and reads the store on every call, so a
// disabled or deleted user or machine is refused on the first call after the
// change. A directory principal's enabled state and groups are read through
// the directory cache on every call too (see dirStep), and its caller's
// Fresh is set by freshUntil: never later than the bound of the answers
// read, and no longer zero for NTLM, so admission may cache it.
//
// The forwarded Identity is checked first, before any store read: evidence
// naming a principal below ProofSecret, or none at ProofSecret or above, is
// ErrInvalid. A ProofSecret identity, NTLM's, is refused ErrAccess while the
// State's identity.ntlm is off, and ErrUnavailable before any State is
// applied, as sign-in is. Then the map
// step: a proven identity maps to the principal sign-in bound its evidence
// to, never to its name again, and that principal's user or machine record is
// re-read, one disabled or deleted refused ErrAccess; a well-known principal,
// root or anonymous, has no record and none is read. A ProofClaimed identity
// maps by its claimed uid (see claimedUID): to the user holding it, refused
// ErrAccess when disabled, to root for 0, else to the well-known anonymous.
// A ProofNone identity maps to the share's Anonymous, the well-known
// anonymous where the policy names none, a call naming no share included. A
// call naming no share stops there, with Mapped set.
//
// On a share, a caller the policy squashes, a ProofNone one, a claimed one
// whose uid no principal holds, or a proven one whose user holds no uid acts
// as the policy's Anonymous, with that principal's closure for its groups, no
// deny-only principal and no flag; a deleted or disabled Anonymous refuses
// it. A caller mapped to the well-known root holds uid 0: a root squash
// replaces it, and unsquashed it is privileged. A claimed uid 65534 is the
// well-known anonymous with its claimed gids: only a squash replaces it.
// Otherwise a proven caller's groups are its closure unioned with those of
// its evidence's SIDs, its deny-only SIDs mapped apart, and a claimed
// caller's are its claimed gids, each mapped, with Group the holder of its
// primary gid (see claimedGroups). On a share whose policy sets ManageGIDs, a
// claimed caller's groups are instead the closure of the principal its uid
// mapped to, with a directory principal's directory groups, and its claimed
// gids other than the primary one are not read. A caller in more than
// groupCap groups is refused.
//
// Access is the share's grant (see grant): for a proven caller with a uid,
// read for the principal it mapped to, with that principal's own groups,
// authenticated, before any squash; for an unsquashed claimed caller, for
// the principal its uid mapped to, with its claimed groups, unauthenticated;
// for any other caller, for the Anonymous it acts as, with Anonymous's
// groups, unauthenticated. A squashed proven caller whose grant is none is
// refused. Access is then narrowed to read where admission narrowed the
// call, and ReadOnly says why it is read. An unsquashed proven caller is
// authenticated, admin where its grant is admin, and privileged where it is
// admin or holds uid 0; an unsquashed claimed caller is privileged where it
// holds uid 0; no other caller holds a flag.
//
// A store error is ErrUnavailable, never a caller.
//
// The caller's Built is the serial of the State the resolution loaded before
// its first store read. A resolution overtaken by an Apply resolves once
// more, and answers that second result.
func (s *Server) Resolve(ctx context.Context, id identity.Identity, p entity.SharePolicy, narrowed identity.ReadOnlyCause) (*identity.Caller, error) {
	return s.resolveAll(ctx, id, p, narrowed, true)
}

// ResolveMark resolves by, the principal that marked a file delete on close,
// as Resolve resolves a Secret identity bound to it, but for identity.ntlm,
// which it does not check.
//
// decision: the unlink a delete-on-close mark runs at the last close is
// resolved with no NTLM gate, since the persisted mark records its marker's
// principal but not the proof it signed in with: gated, every mark, a
// Kerberos one included, would be refused while NTLM is off. The mark was
// made by a caller admitted at the time, and its principal is still re-read,
// so a disable or a removed grant still refuses it. The cost is that a delete
// an NTLM session marked still runs after NTLM is turned off. Overturned if
// the mark records its proof; replay that proof through Resolve then.
func (s *Server) ResolveMark(ctx context.Context, by entity.Principal, p entity.SharePolicy, narrowed identity.ReadOnlyCause) (*identity.Caller, error) {
	return s.resolveAll(ctx, identity.Identity{Proof: identity.ProofSecret, Evidence: identity.Evidence{Principal: by}}, p, narrowed, false)
}

// resolveAll is Resolve, with ntlm saying whether a Secret identity is held to
// identity.ntlm.
func (s *Server) resolveAll(ctx context.Context, id identity.Identity, p entity.SharePolicy, narrowed identity.ReadOnlyCause, ntlm bool) (c *identity.Caller, err error) {
	// Only a sampled request's resolution opens a span: under an unsampled
	// parent, Start would still allocate a span nobody records.
	span := noSpan
	if trace.SpanContextFromContext(ctx).IsSampled() {
		ctx, span = s.tracer.Start(ctx, "identity.resolve", trace.WithAttributes(attribute.Int("identity.proof", int(id.Proof))))
	}
	defer func() { s.finish(span, err) }()

	if err := forwarded(id); err != nil {
		return nil, err
	}
	// The State is loaded once per pass, before its first store read, and the
	// caller stamped with it. A pass overtaken by an Apply runs once more under
	// the State then current, and that second answer is served whatever was
	// applied meanwhile, so a steady rate of Applies never starves a call.
	for range 2 {
		st := s.state.Load()
		if s.loaded != nil {
			s.loaded()
		}
		c, err = s.resolve(ctx, span, st, id, p, narrowed, ntlm)
		if st.serial() == s.Current() {
			break
		}
	}
	return c, err
}

// resolve is one pass of Resolve's map step, squash and grant under st,
// whose serial it stamps on the caller; ntlm holds a Secret identity to
// identity.ntlm.
func (s *Server) resolve(ctx context.Context, span trace.Span, st *State, id identity.Identity, p entity.SharePolicy, narrowed identity.ReadOnlyCause, ntlm bool) (c *identity.Caller, err error) {
	// A Secret caller is refused under the State that turned NTLM off, so
	// a session signed in before the change is refused at its next call.
	if ntlm && id.Proof == identity.ProofSecret {
		if st == nil {
			return nil, fmt.Errorf("%w: no State applied", vfserr.ErrUnavailable)
		}
		if !st.Settings.NTLM {
			return nil, &refusal{reasonNTLMOff, fmt.Errorf("%w: NTLM is off", vfserr.ErrAccess)}
		}
	}
	// A Secret identity carrying SIDs came from a pass-through reply, the
	// only sign-in that gives one SIDs, so once the installation is not
	// joined a session passed through before the leave is refused at its
	// next call. Local NTLM and a delete-on-close mark carry none.
	//
	// decision: the refusal is uncounted, answered as a bare ErrAccess
	// rather than a refusal under a reason, because RFC 18 §9's reasons for
	// identity_resolution_refusals_total are a closed list that names none
	// for it; a label of our own would be a series the RFC does not define.
	// Overturned when the RFC names a reason for it, which then becomes a
	// refusal here.
	if id.Proof == identity.ProofSecret && len(id.Evidence.SIDs) > 0 {
		if st == nil {
			return nil, fmt.Errorf("%w: no State applied", vfserr.ErrUnavailable)
		}
		if !st.Join.Joined {
			return nil, fmt.Errorf("%w: a pass-through session ends when the installation leaves the domain", vfserr.ErrAccess)
		}
	}
	pr := s.deps.Store.Principals()
	proven := id.Proof >= identity.ProofSecret
	claimed := id.Proof == identity.ProofClaimed
	// decision: a zero Anonymous is the well-known anonymous, never the zero
	// principal, which owns every share's root. The store already defaults a
	// share's policy to it, so in production only a call naming no share
	// reaches this with a zero one. The well-known anonymous has no record to
	// delete and no group but gid 65534's, and no grant may name it, so it
	// reaches what an operator opened to everyone or to gid 65534, and nothing
	// more. Overturned if a zero
	// Anonymous is ever meant as "refuse squashed callers"; that then needs
	// its own policy field.
	if p.Anonymous.IsZero() {
		p.Anonymous = entity.AnonymousPrincipal
	}
	mapped := p.Anonymous
	var u entity.User
	switch {
	case proven:
		mapped = id.Evidence.Principal
	case claimed:
		mapped, u, err = s.claimedUID(ctx, st, pr, id)
	}
	span.SetAttributes(attribute.String("identity.principal", mapped.ID.String()))
	if err != nil {
		return nil, err
	}
	if proven {
		if u, err = live(ctx, pr, mapped, reasonDisabled); err != nil {
			return nil, err
		}
	}

	// decision: a local principal's Fresh is the evidence's Expires, zero for
	// NTLM and for every unproven caller, and resolution never checks it: the
	// adapter refuses a request on a context past its Expires. A cache never
	// stores a caller with a zero Fresh, so a local principal resolves on
	// every call and its disable reaches its next call. A directory
	// principal's is set below by freshUntil, from the answers it used.
	// Overturned once each new State reaches a running node, which then
	// bounds such a caller instead.
	c = &identity.Caller{Mapped: mapped, Fresh: id.Evidence.Expires, Built: st.serial()}

	// decision: a proven caller mapped to the well-known root is a file user
	// with uid 0 though no record holds one, and unsquashed it is privileged
	// with no admin grant, as the superuser is on a POSIX server. Only a name
	// an operator linked to root maps to it, so the link is the grant; a
	// share that squashes root takes the privilege away. No sign-in admits
	// that link yet: Kerberos, local NTLM and pass-through all refuse a
	// principal that is not a user or machine, so this waits for a sign-in
	// that binds a linked name to root. Overturned if root on one client
	// must be told apart from root on another. A claimed uid 0 maps to root
	// by the reserved uid alone, unprivileged on a share that squashes root.
	named := proven || claimed
	root := named && mapped == entity.RootPrincipal
	// decision: a claimed uid 65534 is a file user as the well-known
	// anonymous, so only a squash replaces it, and unsquashed it keeps its
	// claimed gids as any claimed uid with a record does. knfsd passes it
	// through the same way, and it gains no right another claimed uid
	// lacks. Any other claimed uid no principal holds still acts as the
	// policy's Anonymous. Overturned if a claimed uid 65534 must be told
	// apart from a squashed caller.
	nobody := claimed && id.Claims.UID == anonymousID
	fileUser := root || nobody || named && slices.ContainsFunc(u.IDs, func(i entity.ProtocolID) bool { return i.Scheme == entity.SchemeUID })

	onShare := p.Share != (entity.ShareID{})
	squashed := !fileUser || p.Squash == entity.SquashAll || root && p.Squash == entity.SquashRoot
	// ManageGIDs replaces an unsquashed claimed caller's gids with its
	// principal's closure (RFC 18 §3.2, §6.3).
	managed := claimed && onShare && !squashed && p.ManageGIDs

	// A directory principal's enabled state and groups are the directory's,
	// read on every resolution; a local principal's step sends no query. Its
	// groups are read only where they are used, on a share for a proven file
	// user or a managed claimed caller: any other claimed caller's groups are
	// its claimed gids, so its step reads the entry alone, refusing it once
	// the directory disables it.
	var dirClosure []entity.Principal
	if entryID, ok := dirEntryID(u); named && ok {
		now := s.deps.Clock.Now()
		var oldest time.Time
		var ch *charges // a Claimed caller's entry read is a lookup it triggers, charged to its client
		if claimed {
			ch = &charges{s: s, client: id.Client}
		}
		if dirClosure, oldest, err = s.dirStep(ctx, st, mapped, entryID, id.Evidence, proven && fileUser && onShare || managed, ch); err != nil {
			return nil, err
		}
		c.Fresh = freshUntil(now, oldest, c.Fresh, st.Settings.DirectoryStaleGrace)
	}

	// decision: a call naming no share, such as a client record's creation,
	// runs the map step alone, under no share's policy, and acts as Mapped:
	// no squash, group or grant applies outside a share. Overturned if a call
	// naming no share ever acts on a share's files.
	if !onShare {
		return c, nil
	}

	// decision: a root squash replaces only a caller mapped to root, as RFC
	// 18 §6.2 has it, so a claimed non-root uid claiming gid 0 keeps root's
	// group on a root-squashed share, where Linux's root_squash also squashes
	// gid 0. root's group grants only what an ACL or a group grant gives it.
	// Overturned if gid 0 is to be squashed with uid 0: drop root's group from an
	// unsquashed claimed caller's groups on a root share then.
	// decision: a claimed identity is squashed before its grant is read, a
	// proven one after. A grant on a claimed uid has no security value, since
	// any client can claim an administrator's uid; a proven principal's grant
	// names who the proof established, so it decides who may reach a
	// squashed share. Overturned if a proof kind between Claimed and Secret
	// is added; it then needs its own order.
	var groups, deny []entity.Principal
	switch {
	case proven && fileUser:
		if groups, deny, err = collect(ctx, pr, mapped, id.Evidence, dirClosure); err != nil {
			return nil, err
		}
		if err := s.capped(ctx, mapped, groups); err != nil {
			return nil, err
		}
		if c.Access, err = grant(ctx, pr, p.Share, mapped, groups, true); err != nil {
			return nil, err
		}
		// decision: a squashed proven caller whose grant is none, its own
		// none or no grant at all, is refused here, at resolution, whatever
		// the call, while an unsquashed one resolves with Access none, which
		// admission refuses unless the call only releases state. Neither
		// refusal is audited. So a squashed caller whose grant was removed
		// cannot release the opens and locks it holds. Overturned once
		// resolution's or admission's refusals are audited, or once
		// resolution is told a call only releases state, to admit that
		// squashed caller as admission admits the unsquashed one.
		if squashed && c.Access == entity.AccessNone {
			return nil, fmt.Errorf("%w: the share grants the caller none", vfserr.ErrAccess)
		}
	case claimed && !squashed:
		// An unsquashed claim's groups are its claimed gids, each mapped
		// (RFC 18 §6.3), or under ManageGIDs its principal's closure, and its
		// grant is read for the principal its uid mapped to, unauthenticated,
		// so the grant to authenticated users never matches it.
		if managed {
			// The credential's gid still names the group a create stamps
			// (RFC 21 §11.1); only the groups the caller holds are replaced.
			primary := id
			primary.Claims.GIDs = nil
			if c.Group, _, err = s.claimedGroups(ctx, st, pr, primary); err != nil {
				return nil, err
			}
			if groups, _, err = collect(ctx, pr, mapped, identity.Evidence{}, dirClosure); err != nil {
				return nil, err
			}
		} else if c.Group, groups, err = s.claimedGroups(ctx, st, pr, id); err != nil {
			return nil, err
		}
		if err := s.capped(ctx, mapped, groups); err != nil {
			return nil, err
		}
		if c.Access, err = grant(ctx, pr, p.Share, mapped, groups, false); err != nil {
			return nil, err
		}
	}
	// decision: squashing replaces the whole principal. A squashed caller
	// acts as the policy's Anonymous with that principal's groups alone, no
	// deny-only principal and every flag false: a squash that kept the
	// mapped principal's groups or SIDs would leave every ACL entry naming
	// them matching. It applies to every protocol alike, so a share's policy
	// means one thing whatever the protocol. Revisit if an operator needs
	// NFS squashed and SMB not on one share; that is two shares today.
	if squashed {
		c.Principal = p.Anonymous
		if _, err := live(ctx, pr, c.Principal, reasonAnonymousMissing); err != nil {
			return nil, err
		}
		if c.Groups, err = closure(ctx, pr, c.Principal); err != nil {
			return nil, err
		}
		if err := s.capped(ctx, c.Principal, c.Groups); err != nil {
			return nil, err
		}
		if !proven || !fileUser {
			if c.Access, err = grant(ctx, pr, p.Share, c.Principal, c.Groups, false); err != nil {
				return nil, err
			}
		}
	} else {
		c.Principal, c.Groups, c.DenyOnly = mapped, groups, deny
		c.Authenticated = proven
		c.Admin = proven && c.Access == entity.AccessAdmin
		c.Privileged = c.Admin || root
	}
	slices.SortFunc(c.Groups, comparePrincipals)
	switch {
	case c.Access == entity.AccessNone:
	case narrowed != identity.ReadOnlyNotNarrowed:
		c.Access, c.ReadOnly = entity.AccessRead, narrowed
	case c.Access == entity.AccessRead:
		c.ReadOnly = identity.ReadOnlyGrant
	}
	return c, nil
}

// capped refuses p's groups when they number more than groupCap, logging
// the count.
//
// decision: deny-only principals do not count toward the cap. It caps
// groups, and a deny-only principal is never one: counting it would refuse a
// restricted token for the denies it carries. Both are still mapped whole or
// the call fails. Overturned if the cap is read to bound a token's SIDs,
// deny-only included.
func (s *Server) capped(ctx context.Context, p entity.Principal, groups []entity.Principal) error {
	if n := len(groups); n > groupCap {
		s.logger.WarnContext(ctx, "identity: caller refused over the group cap", "principal", p.ID.String(), "groups", n, "cap", groupCap)
		return &refusal{reasonGroupCap, fmt.Errorf("%w: the caller is in %d groups, over the cap of %d", vfserr.ErrAccess, n, groupCap)}
	}
	return nil
}

// grant is of's access to share, read from the share's grants in order,
// the first that matches deciding: the grant naming of itself, whatever it
// says; the widest grant naming one of groups; for an authenticated caller,
// the grant naming authenticated users; the grant naming everyone; else
// none. groups never holds a deny-only principal, so a deny-only principal's
// grant never admits.
//
// decision: a principal's own grant overrides its groups', including a
// none. That is how an operator blocks one user of a group without leaving
// the group, and it is the only way to express it with four access levels.
// The cost is that a user granted read alone misses a group's read-write.
// Revisit if operators are shown to expect group grants to widen a user's.
//
// ponytail: reads one grant per group, up to groupCap point reads on a
// cache miss. Read the share's grant list once, under its grant-list
// version, when a profile shows misses dominated by grant reads.
func grant(ctx context.Context, pr metadata.Principals, share entity.ShareID, of entity.Principal, groups []entity.Principal, authenticated bool) (entity.ShareAccess, error) {
	if a, ok, err := pr.Grant(ctx, share, of); err != nil || ok {
		return a, storeErr(err)
	}
	var access entity.ShareAccess
	found := false
	for _, g := range groups {
		a, ok, err := pr.Grant(ctx, share, g)
		if err != nil {
			return 0, unavailable(err)
		}
		if ok {
			found, access = true, max(access, a)
		}
	}
	if found {
		return access, nil
	}
	defaults := []entity.Principal{entity.Everyone}
	if authenticated {
		defaults = []entity.Principal{entity.AuthenticatedUsers, entity.Everyone}
	}
	for _, d := range defaults {
		if a, ok, err := pr.Grant(ctx, share, d); err != nil || ok {
			return a, storeErr(err)
		}
	}
	return entity.AccessNone, nil
}

// storeErr is err as unavailable, nil kept.
func storeErr(err error) error {
	if err == nil {
		return nil
	}
	return unavailable(err)
}

// closure is every group p is in, directly or through nested groups, each
// once, none in stop nor reached only through one. Root and anonymous, which
// have no record to be members by, are in the group of their own number. A
// failed read fails it whole: a partial list can grant access by leaving out
// the group a deny entry names.
//
// decision: a squashed caller, and one proving nothing, is in gid 65534's group,
// as the Linux kernel's NFS server gives it that gid and Samba a guest nobody's.
// An unsquashed claimed uid 0 or 65534 is in the groups it claims, as any claimed
// uid is. Overturned if an operator needs squashed callers told apart from the
// callers who claim the gid.
func closure(ctx context.Context, pr metadata.Principals, p entity.Principal, stop ...entity.Principal) ([]entity.Principal, error) {
	var out []entity.Principal
	if g := p.OwnGroup(); g != p && !slices.Contains(stop, g) {
		out = append(out, g)
	}
	for g, err := range pr.Groups(ctx, p, stop...) {
		if err != nil {
			return nil, unavailable(err)
		}
		out = append(out, g)
	}
	return out, nil
}

// collect is a proven caller's groups and deny-only principals. Its groups
// are the closure of its store memberships, unioned with each group an
// evidence SID maps to and each of dir, its directory groups, and that
// group's closure, so a deny entry naming a parent of a PAC's group still
// matches; each listed once. Each
// deny-only SID maps to a principal in deny, never in groups, and adds none
// of its groups to groups: a group the store reaches only through it goes
// to deny too. collect alone keeps the two lists disjoint. A SID no
// principal holds stays unmapped; a lookup error mapping any SID fails the
// whole collection, since dropping a deny fails open.
//
// decision: a deny-only principal stops every closure walk, so a group the
// store reaches only through it (a parent of a deny-only Finance) is never
// in groups; it is in deny, with the deny-only principal itself. A group the
// PAC lists enabled, or that another membership reaches, stays in groups
// and out of deny. Both sides fail closed: such a parent grants nothing,
// since the directory marked the SID deny-only and RFC 18 §6.3 says it adds
// none of its groups, and a deny entry naming it still matches, since a PAC
// never removes a group the store records. The cost is that a parent the
// directory meant to drop entirely still denies. Overturned if a deny-only
// membership must not carry its parents' denies.
func collect(ctx context.Context, pr metadata.Principals, of entity.Principal, ev identity.Evidence, dir []entity.Principal) (groups, deny []entity.Principal, err error) {
	for _, sd := range ev.DenyOnly {
		d, ok, err := bySID(ctx, pr, sd)
		if err != nil {
			return nil, nil, err
		}
		if ok && !slices.Contains(deny, d) {
			deny = append(deny, d)
		}
	}
	slices.SortFunc(deny, comparePrincipals)
	seen := map[entity.Principal]bool{}
	for _, d := range deny {
		seen[d] = true
	}
	add := func(gs []entity.Principal) {
		for _, g := range gs {
			if !seen[g] {
				seen[g] = true
				groups = append(groups, g)
			}
		}
	}
	gs, err := closure(ctx, pr, of, deny...)
	if err != nil {
		return nil, nil, err
	}
	add(gs)
	mapped := slices.Clone(dir)
	for _, sd := range ev.SIDs {
		g, ok, err := bySID(ctx, pr, sd)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			mapped = append(mapped, g)
		}
	}
	for _, g := range mapped {
		// The user's own SID, first in a PAC, maps to a user, not a group:
		// its closure is the mapped principal's, already collected. A group
		// also marked deny-only stays deny-only.
		if g.Kind != entity.PrincipalGroup || slices.Contains(deny, g) {
			continue
		}
		if gs, err = closure(ctx, pr, g, deny...); err != nil {
			return nil, nil, err
		}
		add(append(gs, g))
	}
	// A parent the store reaches only through a deny-only principal is not
	// in seen yet: it joins deny, so its deny entries still match and it
	// grants nothing.
	for _, d := range slices.Clone(deny) {
		ps, err := closure(ctx, pr, d)
		if err != nil {
			return nil, nil, err
		}
		for _, p := range ps {
			if !seen[p] {
				seen[p] = true
				deny = append(deny, p)
			}
		}
	}
	slices.SortFunc(deny, comparePrincipals)
	return groups, deny, nil
}

// bySID is the principal holding sd's spelling; false when none does.
func bySID(ctx context.Context, pr metadata.Principals, sd identity.SID) (entity.Principal, bool, error) {
	var b bytes.Buffer
	sid.EncodeSID(&b, &sd)
	p, err := pr.ByProtocolID(ctx, entity.ProtocolID{Scheme: entity.SchemeSID, Value: b.String()})
	if merrs.IsNotFoundError(err) {
		return p, false, nil
	}
	if err != nil {
		return p, false, unavailable(err)
	}
	return p, true, nil
}

func comparePrincipals(a, b entity.Principal) int {
	if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	return bytes.Compare(a.ID[:], b.ID[:])
}

// forwarded refuses an Identity inconsistent with itself: evidence below
// ProofSecret, which no sign-in established, or none naming a principal at
// ProofSecret or above, which every sign-in binds.
func forwarded(id identity.Identity) error {
	ev := id.Evidence
	switch {
	case id.Proof > identity.ProofTicket:
		return fmt.Errorf("%w: unknown proof kind %d", vfserr.ErrInvalid, id.Proof)
	case id.Proof >= identity.ProofSecret && ev.Principal.IsZero():
		return fmt.Errorf("%w: a proven identity whose evidence names no principal", vfserr.ErrInvalid)
	case id.Proof < identity.ProofSecret && (!ev.Principal.IsZero() || ev.Name != "" || len(ev.SIDs) > 0 || len(ev.DenyOnly) > 0 || !ev.Expires.IsZero()):
		return fmt.Errorf("%w: evidence on an unproven identity", vfserr.ErrInvalid)
	}
	return nil
}

// live is p's user or machine record, refusing one disabled or deleted,
// counted under reason when it names one; any other principal passes, with
// the zero record. Under reasonDisabled p is the caller's own mapped
// principal, and the refusal is a *ReleaseOnly naming it; the Anonymous a
// squash acts as is refused plainly.
func live(ctx context.Context, pr metadata.Principals, p entity.Principal, reason string) (entity.User, error) {
	if p.Kind != entity.PrincipalUser && p.Kind != entity.PrincipalMachine {
		return entity.User{}, nil
	}
	u, err := pr.User(ctx, p)
	if err != nil && !merrs.IsNotFoundError(err) {
		return u, unavailable(err)
	}
	if err != nil || u.Disabled {
		refused := fmt.Errorf("%w: the principal is disabled or deleted", vfserr.ErrAccess)
		if reason == reasonDisabled {
			refused = &identity.ReleaseOnly{Mapped: p, Err: refused}
		}
		if reason == "" {
			return u, refused
		}
		return u, &refusal{reason, refused}
	}
	return u, nil
}

// finish counts a refusal under its reason and ends the span with the
// outcome. No attribute of the span carries a name or a SID.
func (s *Server) finish(span trace.Span, err error) {
	outcome := "ok"
	var r *refusal
	switch {
	case errors.As(err, &r):
		outcome = r.reason
		s.refusals.WithLabelValues(r.reason).Inc()
	case errors.Is(err, vfserr.ErrInvalid):
		outcome = "invalid"
	case err != nil:
		outcome = "refused"
	}
	span.SetAttributes(attribute.String("identity.outcome", outcome))
	if err != nil {
		span.SetStatus(codes.Error, outcome)
	}
	span.End()
}
