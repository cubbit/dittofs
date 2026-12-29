package identity

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"

	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
)

// claimedUID is the map step of id's claimed uid under st: the principal
// holding it through the uid index, root for 0 and the well-known anonymous
// for 65534, with its user record, zero for a well-known one. A uid no
// principal holds is asked of st's directory, when it has one (see
// claimedDir), and the entry that holds it minted. A uid neither holds maps
// to the well-known anonymous, counted unmapped under uid; one whose user is
// disabled is refused ErrAccess, counted disabled. A store or directory
// error, or a cap reached, is ErrUnavailable, never anonymous.
//
// decision: a claimed uid neither the store nor the directory holds acts as
// anonymous rather than as a principal minted for that number. Any client
// may send any of 2^32 uids, so
// minting on sight would let one host fill the store with principals, each
// owning files no operator can name. The cost is that a client user with no
// record creates files owned by anonymous. Add a share option that mints
// numeric principals, with a cap, when a deployment shows NFS users the store
// cannot hold records for.
func (s *Server) claimedUID(ctx context.Context, st *State, pr metadata.Principals, id identity.Identity) (entity.Principal, entity.User, error) {
	uid := id.Claims.UID
	if holder, ok := reservedIDs[uid]; ok {
		return holder.user, entity.User{}, nil
	}
	p, ok, err := s.claimedNumber(ctx, st, pr, id.Client, entity.SchemeUID, uid)
	if err != nil {
		return p, entity.User{}, err
	}
	if !ok {
		s.unmapped.WithLabelValues("uid").Inc()
		return entity.AnonymousPrincipal, entity.User{}, nil
	}
	u, err := live(ctx, pr, p, reasonDisabled)
	return p, u, err
}

// claimedGroups is an unsquashed claimed caller's primary group, the
// principal holding its claimed gid, and its groups: the holders of that gid
// and of each supplementary gid, each once, a gid no principal holds asked
// of st's directory as claimedUID asks a uid. A gid no principal holds after
// that is no group at all, left out and counted unmapped under gid, and a
// primary gid no principal holds leaves group zero, so a create falls back
// to the user's primary group. A store or directory error, or a cap reached
// for any of its gids, is ErrUnavailable: a directory group minted under
// another number can hold a claimed gid, so a gid left unasked could drop a
// group a deny entry names (RFC 18 §7.3).
//
// decision: where squash is SquashRoot, a claimed gid 0 is read as gid 65534,
// Linux's default for root_squash: the caller is never in root's group, and a
// deny naming gid 65534 reaches it. It is that group whatever the share's
// Anonymous is, as the caller keeps its own principal and must not gain the
// groups of another. Overturned if an operator needs a gid of its own there, as
// anongid gives one.
func (s *Server) claimedGroups(ctx context.Context, st *State, pr metadata.Principals, id identity.Identity, squash entity.Squash) (group entity.Principal, groups []entity.Principal, err error) {
	c := id.Claims
	seen := map[uint32]bool{}
	for i, gid := range append([]uint32{c.GID}, c.GIDs...) {
		if gid == 0 && squash == entity.SquashRoot {
			gid = anonymousID
		}
		if seen[gid] {
			continue
		}
		seen[gid] = true
		holder, ok := reservedIDs[gid]
		g := holder.group
		if !ok {
			if g, ok, err = s.claimedNumber(ctx, st, pr, id.Client, entity.SchemeGID, gid); err != nil {
				return entity.Principal{}, nil, err
			}
		}
		if !ok {
			s.unmapped.WithLabelValues("gid").Inc()
			continue
		}
		if i == 0 {
			group = g
		}
		groups = append(groups, g)
	}
	return group, groups, nil
}

// claimedNumber is the principal a claimed uid or gid n, neither 0 nor
// 65534, names from client: under sssd by the one rule (numberNames), never
// asking the directory by number; otherwise its holder in scheme's index, or
// the entry st's directory holds under n by uidNumber or gidNumber
// (claimedDir).
func (s *Server) claimedNumber(ctx context.Context, st *State, pr metadata.Principals, client netip.Addr, scheme entity.ProtocolScheme, n uint32) (entity.Principal, bool, error) {
	if st.sssd() {
		return s.numberNames(ctx, st, scheme, n, true, client)
	}
	p, ok, err := byNumber(ctx, pr, scheme, n)
	if err != nil || ok {
		return p, ok, err
	}
	by := directory.ByUID
	if scheme == entity.SchemeGID {
		by = directory.ByGID
	}
	return s.claimedDir(ctx, st, client, by, []byte(strconv.FormatUint(uint64(n), 10)), scheme == entity.SchemeGID)
}

// claimedDir is the principal of the entry st's directory holds under value
// by by, a uid or gid by ByUID or ByGID, or a SID by BySID, minted if no
// record holds it, when the entry is a group just when group is set, for a Claimed caller
// from client: false with no directory, when no entry holds n, or when the
// entry is one no record is minted for, a computer's account or an entry
// of another domain among them. Every query the lookup sends, the uid or gid
// question and a user's closure query, is charged to client's lookup cap,
// and every record it mints to the node's mint cap; a cap reached refuses
// the call ErrUnavailable, counted lookup_cap. A directory error, or an
// answer neither fresh nor within the stale grace, is ErrUnavailable,
// counted directory_unavailable, and writes nothing.
//
// decision: a claimed number the directory holds mints the entry's
// principal, although an unauthenticated Find never mints. Owners, ACL
// entries, quotas and audit all key on one principal, so an AUTH_SYS user
// who also signs in over Kerberos or SMB must be one record, not a number
// beside it, and without the mint no directory user is minted where nothing
// signs in with a proof. The guards keep the claim from buying more than the
// directory already says: no record for a number it does not know, a mint
// rate no client can raise, and a record bound to the entry's ID that
// follows the entry. Overturned if identity_mints_total{kind="user"} is seen
// rising at the node cap while no user signs in; mints then need a proof.
//
// decision: a number two directory entries hold is refused ErrAccess, never
// minted and never anonymous, since a mint is made only on one entry's word;
// the directory cache counts the lookup ambiguous. A directory with
// duplicate numbers locks those users out until it is fixed. Overturned if
// an operator needs one of the two entries preferred.
func (s *Server) claimedDir(ctx context.Context, st *State, client netip.Addr, by directory.Key, value []byte, group bool) (entity.Principal, bool, error) {
	if st == nil || st.Directory == nil {
		return entity.Principal{}, false, nil
	}
	if st.dir == nil {
		return entity.Principal{}, false, dirRefusal(errors.New("identity: a directory with no client"))
	}
	ctx, cancel := directory.Bounded(ctx, s.deps.Clock, directoryBound, errDirectoryBound)
	defer cancel()
	ch := &charges{s: s, client: client}
	e, queried, err := st.dir.lookupCharged(ctx, by, value, st.Settings.DirectoryStaleGrace, false, ch.lookup)
	switch {
	case errors.Is(err, errLookupCap):
		return entity.Principal{}, false, err
	case errors.Is(err, directory.ErrAmbiguous):
		return entity.Principal{}, false, fmt.Errorf("%w: identity: two directory entries hold one claimed number", vfserr.ErrAccess)
	case err != nil:
		return entity.Principal{}, false, dirRefusal(err)
	case !e.found, e.ans.Group != group:
		return entity.Principal{}, false, nil
	}
	p, err := s.dirPrincipal(ctx, st, e.ans, queried, true, ch)
	var r *refusal
	switch {
	case errors.Is(err, vfserr.ErrUnknownPrincipal):
		return entity.Principal{}, false, nil
	case errors.As(err, &r):
		return entity.Principal{}, false, err
	case errors.Is(err, vfserr.ErrUnavailable):
		return entity.Principal{}, false, dirRefusal(err)
	case err != nil:
		return entity.Principal{}, false, err
	}
	return p, true, nil
}

// byNumber is the principal holding n in scheme's index; false when none
// does.
func byNumber(ctx context.Context, pr metadata.Principals, scheme entity.ProtocolScheme, n uint32) (entity.Principal, bool, error) {
	p, err := pr.ByProtocolID(ctx, entity.ProtocolID{Scheme: scheme, Value: strconv.FormatUint(uint64(n), 10)})
	if merrs.IsNotFoundError(err) {
		return entity.Principal{}, false, nil
	}
	if err != nil {
		return entity.Principal{}, false, unavailable(err)
	}
	return p, true, nil
}
