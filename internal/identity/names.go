package identity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// unmappedSpec counts the uids, gids, SIDs and owner strings no record holds:
// those Find answered no principal for, and those it answered a bare number
// for. A claimed uid's map step counts its own.
var unmappedSpec = metrics.Spec{
	Name:   "identity_unmapped_total",
	Help:   "Spellings no record holds, by scheme: those Find refused, and the bare uids and gids it answered.",
	Labels: []string{"scheme"},
}

// unmappedLabel is the label a scheme's misses are counted under; a scheme
// with none is not counted.
var unmappedLabel = map[identity.Scheme]string{
	identity.SchemeUID: "uid", identity.SchemeGID: "gid", identity.SchemeSID: "sid",
	identity.SchemeOwner: "owner", identity.SchemeOwnerGroup: "owner",
	identity.SchemeWho: "owner", identity.SchemeWhoGroup: "owner",
}

// unmappedLabelOf is the label a miss of sp is counted under: a who naming a
// SID is counted as one, any other by its scheme.
func unmappedLabelOf(sp identity.Spelling) (string, bool) {
	if isWho(sp.Scheme) {
		if _, _, ok := whoSID(sp.Text); ok {
			return "sid", true
		}
	}
	label, ok := unmappedLabel[sp.Scheme]
	return label, ok
}

// wellKnownSIDs spells the well-known principals that have a SID of their
// own. OWNER@ and GROUP@ have none: an adapter spells them as the file's
// owner or group.
var wellKnownSIDs = []struct {
	p   entity.Principal
	sid *sid.SID
}{
	{entity.Everyone, sid.WellKnownEveryone},
	{entity.OwnerRights, sid.WellKnownOwnerRights},
	{entity.CreatorOwner, sid.WellKnownCreatorOwner},
	{entity.CreatorGroup, sid.WellKnownCreatorGroup},
	{entity.AuthenticatedUsers, sid.WellKnownAuthenticatedUsers},
	{entity.BuiltinUsers, sid.WellKnownBuiltinUsers},
	{entity.Administrators, sid.WellKnownAdministrators},
	{entity.Network, sid.WellKnownNetwork},
	{entity.System, sid.WellKnownSystem},
	{entity.AnonymousPrincipal, sid.WellKnownAnonymous},
	{entity.RootPrincipal, sid.WellKnownUnixRoot},
	{entity.RootGroupPrincipal, sid.WellKnownUnixRootGroup},
	{entity.AnonymousGroupPrincipal, sid.WellKnownUnixAnonymousGroup},
}

// anonymousID is the uid the well-known anonymous holds by rule, and the gid its
// group does.
const anonymousID = 65534

// reservedIDs are the uids and gids the well-known principals hold by rule:
// under each number, root or anonymous as a uid and its group as a gid.
var reservedIDs = map[uint32]struct{ user, group entity.Principal }{
	0:           {entity.RootPrincipal, entity.RootGroupPrincipal},
	anonymousID: {entity.AnonymousPrincipal, entity.AnonymousGroupPrincipal},
}

// reservedID is the number p holds by rule, a gid when p is a group; false for
// any other principal.
func reservedID(p entity.Principal) (uint32, bool) {
	if p.Kind != entity.PrincipalSpecial {
		return 0, false
	}
	for n, holder := range reservedIDs {
		if p == holder.user || p == holder.group {
			return n, true
		}
	}
	return 0, false
}

// deferred refuses a scheme Spell and Find do not serve yet.
//
// decision: oidc answers ErrInvalid, not ErrUnknownPrincipal: it needs its
// rows, which do not exist yet, and "no one holds it" would be read by a
// client as data. Withdraw it when its rows land.
func deferred(scheme identity.Scheme) error {
	switch {
	case scheme == identity.SchemeOIDC:
		return fmt.Errorf("%w: the %d scheme is not served yet", vfserr.ErrInvalid, scheme)
	case scheme.Stored(), scheme == identity.SchemeQualified, scheme == identity.SchemeOwner, scheme == identity.SchemeOwnerGroup, isWho(scheme):
		return nil
	}
	return fmt.Errorf("%w: unknown scheme %d", vfserr.ErrInvalid, scheme)
}

// Spell returns p's spelling in scheme, or ErrUnknownPrincipal. A stored
// spelling is read off p's record; qualified is derived from its name and the
// NetBIOS name of the State applied when the call reads it, the owner
// schemes from its name or number and that State's NFSv4 domain, and the who
// schemes as the owner ones, else from its SID and that domain.
//
// decision: a deleted principal is ErrUnknownPrincipal, which an SMB adapter
// shows as the null SID, not as the SID it had, because deleting a principal
// drops its index rows and its SID with them. The cost is that two deleted
// owners look alike in the security tab. Keep deleted principals' SIDs as
// tombstone rows when an operator needs to tell them apart.
func (s *Server) Spell(ctx context.Context, p entity.Principal, scheme identity.Scheme) (identity.Spelling, error) {
	if err := deferred(scheme); err != nil {
		return identity.Spelling{}, err
	}
	if isWho(scheme) && !whoKind(p, scheme) {
		return identity.Spelling{}, vfserr.ErrUnknownPrincipal
	}
	if p.WellKnown() {
		if isWho(scheme) {
			return s.spellWhoWellKnown(p, scheme)
		}
		return spellWellKnown(p, scheme)
	}
	var name string
	var ids entity.ProtocolIDs
	n, numeric := p.Numeric()
	switch {
	case numeric:
		// A number no record holds is spelled as a nameless principal holding
		// only that uid or gid: its number in the uid, gid and owner schemes,
		// and no SID, so SMB shows it as the null SID.
		id := entity.ProtocolID{Scheme: entity.SchemeUID, Value: strconv.FormatUint(uint64(n), 10)}
		if p.Kind == entity.PrincipalGroup {
			id.Scheme = entity.SchemeGID
		}
		ids = entity.ProtocolIDs{id}
		if (scheme == identity.SchemeUID && p.Kind == entity.PrincipalUser) || (scheme == identity.SchemeGID && p.Kind == entity.PrincipalGroup) {
			return identity.Spelling{Scheme: scheme, Num: s.state.Load().shownNumber(ids, n)}, nil
		}
	case p.Kind == entity.PrincipalGroup:
		g, err := s.deps.Store.Records().Group(ctx, p)
		if err != nil {
			return s.spellUnheld(scheme, unknown(err))
		}
		name, ids = g.Name, g.IDs
	case p.Kind == entity.PrincipalUser, p.Kind == entity.PrincipalMachine:
		u, err := s.deps.Store.Principals().User(ctx, p)
		if err != nil {
			return s.spellUnheld(scheme, unknown(err))
		}
		name, ids = u.Name, u.IDs
	default:
		return s.spellUnheld(scheme, vfserr.ErrUnknownPrincipal)
	}
	sp := identity.Spelling{Scheme: scheme}
	switch scheme {
	case identity.SchemeUserName, identity.SchemeGroupName:
		if (scheme == identity.SchemeUserName) != (p.Kind == entity.PrincipalUser) || name == "" {
			return identity.Spelling{}, vfserr.ErrUnknownPrincipal
		}
		sp.Text = name
		return sp, nil
	case identity.SchemeQualified:
		if name == "" {
			return identity.Spelling{}, vfserr.ErrUnknownPrincipal
		}
		st := s.state.Load()
		if st == nil {
			return identity.Spelling{}, fmt.Errorf("%w: no State applied", vfserr.ErrUnavailable)
		}
		domain := st.Settings.NetBIOSName
		if has(ids, entity.SchemeDir) {
			// A directory principal is spelled under the directory's domain.
			if st.Directory == nil {
				return identity.Spelling{}, vfserr.ErrUnknownPrincipal
			}
			domain = st.Directory.NetBIOSDomain
		}
		sp.Text = domain + `\` + name
		return sp, nil
	case identity.SchemeOwner, identity.SchemeOwnerGroup:
		return s.spellOwner(p, scheme, name, ids)
	case identity.SchemeWho, identity.SchemeWhoGroup:
		return s.spellWho(p, scheme, name, ids)
	}
	i := slices.IndexFunc(ids, func(id entity.ProtocolID) bool { return id.Scheme == stored(scheme) })
	if i < 0 {
		return identity.Spelling{}, vfserr.ErrUnknownPrincipal
	}
	v := ids[i].Value
	switch scheme {
	case identity.SchemeUID, identity.SchemeGID:
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return identity.Spelling{}, fmt.Errorf("identity: %v holds %s %q: %w", p, ids[i].Scheme, v, err)
		}
		sp.Num = s.state.Load().shownNumber(ids, uint32(n))
	case identity.SchemeSID:
		d, n, err := sid.DecodeSID([]byte(v))
		if err != nil {
			return identity.Spelling{}, fmt.Errorf("identity: %v holds an undecodable SID: %w", p, err)
		}
		// Find re-encodes the SID without the trailing bytes and would miss the row.
		if n != len(v) {
			return identity.Spelling{}, fmt.Errorf("identity: %v holds a SID with %d trailing bytes", p, len(v)-n)
		}
		sp.SID = *d
	default:
		sp.Text = v
	}
	return sp, nil
}

// spellWellKnown spells a well-known principal: root and anonymous by their
// reserved uid, their groups by the gid, in the owner schemes too, and each with
// a SID by it.
//
// decision: anonymous's owner string is 65534, never nobody@domain, since
// Find would resolve that name to a local user named nobody. Overturned if a
// client is shown to need the name.
func spellWellKnown(p entity.Principal, scheme identity.Scheme) (identity.Spelling, error) {
	switch scheme {
	case identity.SchemeOwner, identity.SchemeOwnerGroup:
		if n, ok := reservedID(p); ok && p.IsGroup() == (scheme == identity.SchemeOwnerGroup) {
			return identity.Spelling{Scheme: scheme, Text: strconv.FormatUint(uint64(n), 10)}, nil
		}
	case identity.SchemeUID, identity.SchemeGID:
		if n, ok := reservedID(p); ok && p.IsGroup() == (scheme == identity.SchemeGID) {
			return identity.Spelling{Scheme: scheme, Num: n}, nil
		}
	case identity.SchemeSID:
		for _, w := range wellKnownSIDs {
			if w.p == p {
				return identity.Spelling{Scheme: scheme, SID: *w.sid}, nil
			}
		}
	}
	return identity.Spelling{}, vfserr.ErrUnknownPrincipal
}

// Find returns the principal holding sp, or ErrUnknownPrincipal: through the
// index rows for a stored scheme, a uid or gid no record holds being its own
// NumericUser or NumericGroup where no directory is configured, by name for
// qualified, by name or number for the owner schemes, and as the owner
// schemes or by SID for the who schemes. A SID of the directory's domain no
// principal holds is asked of the directory, and its holder minted, only with
// o.Mint; a qualified name of the directory's domain is asked of the
// directory, and its holder minted with o.Mint. It never returns an API-only
// account, and counts a uid, gid, SID, owner string or who no principal
// holds, a bare number it answers among them.
func (s *Server) Find(ctx context.Context, sp identity.Spelling, o identity.FindOpts) (entity.Principal, error) {
	p, err := s.find(ctx, sp, o)
	_, numeric := p.Numeric()
	if label, ok := unmappedLabelOf(sp); ok && (numeric || errors.Is(err, vfserr.ErrUnknownPrincipal)) {
		s.unmapped.WithLabelValues(label).Inc()
	}
	return p, err
}

func (s *Server) find(ctx context.Context, sp identity.Spelling, o identity.FindOpts) (entity.Principal, error) {
	if err := deferred(sp.Scheme); err != nil {
		return entity.Principal{}, err
	}
	pr := s.deps.Store.Principals()
	switch sp.Scheme {
	case identity.SchemeUID, identity.SchemeGID:
		// decision: a uid or gid is found through the index alone, never asked
		// of the directory, so no attribute a client sets, a uid or a decimal
		// owner string, makes the server query the directory or mint.
		// Overturned if a client is shown setting the uid of a directory user
		// it has never presented.
		//
		// decision: with no directory, a uid or gid no record holds is the
		// number's own principal, NumericUser or NumericGroup, never
		// ErrUnknownPrincipal, so a chown to any number succeeds and the file
		// shows that number. A who refuses one (findWho), so an ACL entry a
		// client sets still names only a record. The cost and ceiling are
		// entity.NumericUser's. With a directory the number stays
		// ErrUnknownPrincipal: the directory may hold it for a user not yet
		// minted, and a file owned by the bare number would not be that
		// user's once the mint gives the user a principal of its own.
		// Overturned with the decision above, once Find asks the directory.
		if holder, ok := reservedIDs[sp.Num]; ok {
			if sp.Scheme == identity.SchemeGID {
				return holder.group, nil
			}
			return holder.user, nil
		}
		if st := s.state.Load(); st.sssd() {
			return s.findSSSD(ctx, st, sp)
		}
		p, err := found(pr.ByProtocolID(ctx, entity.ProtocolID{Scheme: stored(sp.Scheme), Value: strconv.FormatUint(uint64(sp.Num), 10)}))
		switch {
		case !errors.Is(err, vfserr.ErrUnknownPrincipal):
			return p, err
		}
		st := s.state.Load()
		switch {
		case st == nil:
			return entity.Principal{}, fmt.Errorf("%w: no State applied", vfserr.ErrUnavailable)
		case sp.Num == entity.NoID:
			return entity.Principal{}, fmt.Errorf("%w: %d is (uid_t)-1, which chown(2) reads as leave unchanged", vfserr.ErrInvalid, sp.Num)
		case st.Directory != nil:
			return p, err
		case sp.Scheme == identity.SchemeGID:
			return entity.NumericGroup(sp.Num), nil
		}
		return entity.NumericUser(sp.Num), nil
	case identity.SchemeSID:
		for _, w := range wellKnownSIDs {
			if w.sid.Equal(&sp.SID) {
				return w.p, nil
			}
		}
		var b bytes.Buffer
		sid.EncodeSID(&b, &sp.SID)
		p, err := found(pr.ByProtocolID(ctx, entity.ProtocolID{Scheme: entity.SchemeSID, Value: b.String()}))
		if errors.Is(err, vfserr.ErrUnknownPrincipal) {
			return s.findDirectorySID(ctx, s.state.Load(), b.Bytes(), o.Mint)
		}
		return p, err
	case identity.SchemeGroupName:
		return found(pr.ByName(ctx, entity.PrincipalGroup, sp.Text))
	case identity.SchemeUserName:
		p, err := found(pr.ByName(ctx, entity.PrincipalUser, sp.Text))
		return s.fileUser(ctx, p, err)
	case identity.SchemeKrb, identity.SchemeDir:
		p, err := found(pr.ByProtocolID(ctx, entity.ProtocolID{Scheme: stored(sp.Scheme), Value: sp.Text}))
		return s.fileUser(ctx, p, err)
	case identity.SchemeOwner, identity.SchemeOwnerGroup:
		return s.findOwner(ctx, sp)
	case identity.SchemeWho, identity.SchemeWhoGroup:
		return s.findWho(ctx, sp)
	}
	return s.findQualified(ctx, sp.Text, o.Mint)
}

// findSSSD is Find of a uid or gid a client sets under sssd, neither 0 nor
// 65534: the principal the one rule names (numberNames), never minted, and
// ErrUnknownPrincipal for a number that names no one; 4294967295 is
// ErrInvalid, as chown(2) reads it as leave unchanged.
func (s *Server) findSSSD(ctx context.Context, st *State, sp identity.Spelling) (entity.Principal, error) {
	if sp.Num == entity.NoID {
		return entity.Principal{}, fmt.Errorf("%w: %d is (uid_t)-1, which chown(2) reads as leave unchanged", vfserr.ErrInvalid, sp.Num)
	}
	p, ok, err := s.numberNames(ctx, st, stored(sp.Scheme), sp.Num, false, netip.Addr{})
	switch {
	case err != nil:
		return entity.Principal{}, err
	case !ok:
		return entity.Principal{}, vfserr.ErrUnknownPrincipal
	}
	return p, nil
}

// findQualified maps DOMAIN\name by name when DOMAIN is the installation's
// NetBIOS name, and through the directory, minting with mint, when it is the
// directory's NetBIOS domain, each compared with ASCII letters folded.
//
// decision: a name a user and a group share maps to the user, as a POSIX
// user's private group shares its name; the group is still found by SID and
// by its group name. Overturned if lsarpc must tell the two apart by
// qualified name alone.
func (s *Server) findQualified(ctx context.Context, text string, mint bool) (entity.Principal, error) {
	domain, name, ok := strings.Cut(text, `\`)
	if !ok || domain == "" || name == "" {
		return entity.Principal{}, fmt.Errorf("%w: a qualified name is DOMAIN\\name", vfserr.ErrInvalid)
	}
	st := s.state.Load()
	if st == nil {
		return entity.Principal{}, fmt.Errorf("%w: no State applied", vfserr.ErrUnavailable)
	}
	if !asciiEqualFold(domain, st.Settings.NetBIOSName) {
		if st.Directory == nil || !asciiEqualFold(domain, st.Directory.NetBIOSDomain) {
			return entity.Principal{}, vfserr.ErrUnknownPrincipal
		}
		return s.findDirectoryName(ctx, st, name, mint, directory.ByUserName, directory.ByGroupName)
	}
	pr := s.deps.Store.Principals()
	p, err := found(pr.ByName(ctx, entity.PrincipalUser, name))
	if p, err = s.fileUser(ctx, p, err); !errors.Is(err, vfserr.ErrUnknownPrincipal) {
		return p, err
	}
	return found(pr.ByName(ctx, entity.PrincipalGroup, name))
}

// fileUser passes p through unless it is an API-only account, a user with no
// uid, which no file protocol may present.
func (s *Server) fileUser(ctx context.Context, p entity.Principal, err error) (entity.Principal, error) {
	if err != nil || p.Kind != entity.PrincipalUser {
		return p, err
	}
	u, err := s.deps.Store.Principals().User(ctx, p)
	if err != nil {
		return entity.Principal{}, unknown(err)
	}
	if !has(u.IDs, entity.SchemeUID) {
		return entity.Principal{}, vfserr.ErrUnknownPrincipal
	}
	return p, nil
}

// storedAs is the store's scheme of each identity scheme with protocol-ID
// index rows; the name schemes have name rows instead.
var storedAs = map[identity.Scheme]entity.ProtocolScheme{
	identity.SchemeUID: entity.SchemeUID, identity.SchemeGID: entity.SchemeGID, identity.SchemeSID: entity.SchemeSID,
	identity.SchemeKrb: entity.SchemeKerberos, identity.SchemeDir: entity.SchemeDir,
}

func stored(scheme identity.Scheme) entity.ProtocolScheme { return storedAs[scheme] }

func has(ids entity.ProtocolIDs, scheme entity.ProtocolScheme) bool {
	return slices.ContainsFunc(ids, func(id entity.ProtocolID) bool { return id.Scheme == scheme })
}

// unknown is ErrUnknownPrincipal for a store's "not found", and any other
// error unchanged, so an outage never reads as a principal no one holds.
func unknown(err error) error {
	if merrs.IsNotFoundError(err) {
		return vfserr.ErrUnknownPrincipal
	}
	return err
}

func found(p entity.Principal, err error) (entity.Principal, error) {
	if err != nil {
		return entity.Principal{}, unknown(err)
	}
	return p, nil
}

// asciiEqualFold compares two ASCII names with ASCII letters folded only, so
// the Kelvin sign never matches k as strings.EqualFold would have it.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		x, y := a[i], b[i]
		if 'a' <= x && x <= 'z' {
			x -= 'a' - 'A'
		}
		if 'a' <= y && y <= 'z' {
			y -= 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
