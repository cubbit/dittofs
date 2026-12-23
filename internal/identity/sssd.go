package identity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"strconv"
	"time"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/identity/idmap"
	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// domainSIDBound is how long an apply's read of the directory's domain SID
// may take, a directory query's timeout (RFC 18 §5.1).
const domainSIDBound = 5 * time.Second

// errDomainSIDBound ends a domain SID read that ran past domainSIDBound.
var errDomainSIDBound = errors.New("identity: the domain SID read ran past its 5-second bound")

// errDirectoryReplaced refuses a domain SID read by a directory client that
// is no longer the applied one, whose SID may be another domain's.
var errDirectoryReplaced = fmt.Errorf("%w: identity: the directory client was replaced during its domain SID read", vfserr.ErrUnavailable)

// storedIDMap is the installation's IDMap record, read under Apply's lock,
// which every write of it applies under too; or the applied State's when the
// store does not answer, so a failed read moves nothing.
func (s *Server) storedIDMap() entity.IDMap {
	in, err := s.deps.Store.Installation(context.Background())
	if err == nil {
		return in.IDMap
	}
	s.logger.Warn("identity: the installation's IDMap record does not read; the last one is kept", "error", err)
	if cur := s.state.Load(); cur != nil {
		return cur.idMap
	}
	return entity.IDMap{}
}

// startDomainSIDRead starts, under Apply's lock, a read of the directory's
// domain SID for st on a goroutine of its own, so a dead domain controller
// holds no apply: under sssd, with an ad directory client, unless the client
// has read the SID the record holds, and while no read runs for that client.
func (s *Server) startDomainSIDRead(st *State) {
	if !st.sssd() || st.dir == nil || st.Directory == nil || !st.Directory.IsAD() {
		return
	}
	if b := st.dir.knownSID(); b != nil {
		if v, err := decodeSID(b); err == nil && sid.FormatSID(v) == st.idMap.DomainSID {
			return
		}
	}
	if !st.dir.reading.CompareAndSwap(false, true) {
		return
	}
	dc := st.dir
	s.sidReads.Add(1)
	go func() {
		// Deferred in reverse: the slot is free before the hook reports the
		// read's end, and the hook runs before Stop stops waiting.
		defer s.sidReads.Done()
		if s.sidRead != nil {
			defer s.sidRead()
		}
		defer dc.reading.Store(false)
		s.refreshDomainSID(dc)
	}()
}

// refreshDomainSID reads dc's domain SID, off Apply's lock and under
// domainSIDBound, and stores it with storeDomainSID. A failed read leaves
// the record and the State.
func (s *Server) refreshDomainSID(dc *dirCache) {
	ctx, cancel := directory.Bounded(dc.life, s.deps.Clock, domainSIDBound, errDomainSIDBound)
	defer cancel()
	b, err := dc.domainSID(ctx)
	if err != nil {
		s.logger.Warn("identity: the directory's domain SID does not read; the stored one is kept", "error", err)
		return
	}
	if s.sidAnswer != nil {
		s.sidAnswer()
	}
	if err := s.storeDomainSID(ctx, dc, b); err != nil && !errors.Is(err, errDirectoryReplaced) {
		s.logger.Warn("identity: the directory's domain SID does not store; the stored one is kept", "error", err)
	}
}

// storeDomainSID records b, the domain SID dc read, in the IDMap record,
// clearing its past table when it differs, and applies a State holding it:
// under Apply's lock, so no apply or other write of the record interleaves.
// It writes nothing when the record holds that SID already, and refuses a
// SID that does not decode or that SSSD maps no domain of, ErrUnavailable,
// and errDirectoryReplaced when dc is no longer the applied client.
func (s *Server) storeDomainSID(ctx context.Context, dc *dirCache, b []byte) error {
	v, err := decodeSID(b)
	if err != nil {
		return err
	}
	read := sid.FormatSID(v)
	if !idmap.CanonicalSID(read) {
		return fmt.Errorf("%w: identity: the directory's domain SID %s is not one SSSD maps", vfserr.ErrUnavailable, read)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.state.Load()
	if cur == nil || !cur.sssd() || cur.dir != dc {
		return errDirectoryReplaced
	}
	if cur.idMap.DomainSID == read {
		return nil
	}
	if err := s.deps.Store.Minter().SetIDMapDomainSID(ctx, read); err != nil {
		return unavailable(err)
	}
	s.applyIDMap(cur, entity.IDMap{DomainSID: read})
	return nil
}

// raisePastTable applies the past-table RIDs a mint stored: each k raised to
// its RID when that is higher.
func (s *Server) raisePastTable(past map[uint32]uint32) {
	if len(past) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.state.Load()
	if cur == nil || !cur.sssd() {
		return
	}
	m := entity.IDMap{DomainSID: cur.idMap.DomainSID, PastTable: maps.Clone(cur.idMap.PastTable)}
	raised := false
	for k, rid := range past {
		if old, ok := m.PastTable[k]; !ok || rid > old {
			if m.PastTable == nil {
				m.PastTable = map[uint32]uint32{}
			}
			m.PastTable[k], raised = rid, true
		}
	}
	if raised {
		s.applyIDMap(cur, m)
	}
}

// applyIDMap stores, under Apply's lock, a State that is cur with the IDMap
// record m and its plan built again, under a new serial.
func (s *Server) applyIDMap(cur *State, m entity.IDMap) {
	st := *cur
	st.idMap = m
	st.plan = idmap.SourcePlan(st.Settings.IDSource, m.DomainSID, m.PastTable)
	s.serial++
	st.Serial = s.serial
	s.state.Store(&st)
}

// inSpan reports whether n lies in st's sssd span [range_min, range_max).
func (st *State) inSpan(n uint32) bool {
	lo, hi, on := st.Settings.IDSource.Span()
	return on && lo <= uint64(n) && uint64(n) < hi
}

// namedBy reports whether a principal holding ids, which hold n in scheme,
// is the one n names under sssd: inside the span, the principal whose own
// SID's formula ID n is, of a key of the directory's domain in no
// collision; outside it, a local principal, or a directory principal whose
// n lies in identity.id_range.
func (st *State) namedBy(ids entity.ProtocolIDs, n uint32) bool {
	if !st.inSpan(n) {
		return !has(ids, entity.SchemeDir) || st.Settings.IDRange.Lo <= n && n <= st.Settings.IDRange.Hi
	}
	want, ok := st.formulaSID(n)
	if !ok {
		return false
	}
	v, _ := spellingOf(ids, entity.SchemeSID)
	return v == string(want)
}

// formulaSID is the binary SID whose formula ID n is under st's plan; false
// for a number of no free key of the directory's domain.
func (st *State) formulaSID(n uint32) ([]byte, bool) {
	pl := st.plan
	rid, ok := pl.Claim(n)
	if !ok {
		return nil, false
	}
	d, err := sid.ParseSIDString(pl.Domain() + "-" + strconv.FormatUint(uint64(rid), 10))
	if err != nil {
		return nil, false
	}
	var b bytes.Buffer
	sid.EncodeSID(&b, d)
	return b.Bytes(), true
}

// spellingOf is the value of ids' spelling in scheme; false for none.
func spellingOf(ids entity.ProtocolIDs, scheme entity.ProtocolScheme) (string, bool) {
	for _, id := range ids {
		if id.Scheme == scheme {
			return id.Value, true
		}
	}
	return "", false
}

// shownNumber is what Spell shows for a principal holding ids, whose stored
// number in its scheme is n: n under attributes or when n names it, else the
// anonymous 65534, which no client maps to another user.
func (st *State) shownNumber(ids entity.ProtocolIDs, n uint32) uint32 {
	if !st.sssd() || st.namedBy(ids, n) {
		return n
	}
	return anonymousID
}

// numberNames is the one rule (RFC 18 §4.7): the principal n names under
// sssd in scheme, a uid or a gid, or false. Inside the span it is the
// holder of the SID whose formula ID n is, found by the sid index, when it
// holds n; a claim (mint set, from client) with no such holder, and no
// principal holding n, asks the directory for that SID under the claim caps
// and mints its entry, naming it only when it then holds n. Outside the span
// it is n's holder in the uid or gid index when namedBy takes it. The
// directory is never asked by number; 0 and 65534 are the caller's.
func (s *Server) numberNames(ctx context.Context, st *State, scheme entity.ProtocolScheme, n uint32, mint bool, client netip.Addr) (entity.Principal, bool, error) {
	if n == entity.NoID {
		return entity.Principal{}, false, nil
	}
	pr := s.deps.Store.Principals()
	if !st.inSpan(n) {
		p, ok, err := byNumber(ctx, pr, scheme, n)
		if err != nil || !ok {
			return entity.Principal{}, false, err
		}
		return s.holding(ctx, p, scheme, n, func(ids entity.ProtocolIDs) bool { return st.namedBy(ids, n) })
	}
	want, ok := st.formulaSID(n)
	if !ok {
		return entity.Principal{}, false, nil
	}
	p, err := found(pr.ByProtocolID(ctx, entity.ProtocolID{Scheme: entity.SchemeSID, Value: string(want)}))
	switch {
	case err == nil:
		return s.holding(ctx, p, scheme, n, nil)
	case !errors.Is(err, vfserr.ErrUnknownPrincipal):
		return entity.Principal{}, false, unavailable(err)
	case !mint:
		return entity.Principal{}, false, nil
	}
	// Another principal holding n is not the SID's, so the claim names no one,
	// and the entry it would mint would be given another number.
	if _, held, err := byNumber(ctx, pr, scheme, n); err != nil || held {
		return entity.Principal{}, false, err
	}
	p, ok, err = s.claimedDir(ctx, st, client, directory.BySID, want, scheme == entity.SchemeGID)
	if err != nil || !ok {
		return entity.Principal{}, false, err
	}
	return s.holding(ctx, p, scheme, n, nil)
}

// holding is p when its record holds n in scheme and named, when set, takes
// its spellings. Inside the span p was found by the SID n is the formula ID
// of, so holding n is all that is left to check.
func (s *Server) holding(ctx context.Context, p entity.Principal, scheme entity.ProtocolScheme, n uint32, named func(entity.ProtocolIDs) bool) (entity.Principal, bool, error) {
	ids, err := s.idsOf(ctx, p)
	if err != nil {
		return entity.Principal{}, false, err
	}
	v, ok := spellingOf(ids, scheme)
	if !ok || v != strconv.FormatUint(uint64(n), 10) || named != nil && !named(ids) {
		return entity.Principal{}, false, nil
	}
	return p, true, nil
}

// idsOf is p's spellings as its record holds them; none for a principal
// with no live record.
func (s *Server) idsOf(ctx context.Context, p entity.Principal) (entity.ProtocolIDs, error) {
	var ids entity.ProtocolIDs
	var err error
	if p.Kind == entity.PrincipalGroup {
		var g entity.Group
		g, err = s.deps.Store.Records().Group(ctx, p)
		ids = g.IDs
	} else {
		var u entity.User
		u, err = s.deps.Store.Principals().User(ctx, p)
		ids = u.IDs
	}
	if errors.Is(unknown(err), vfserr.ErrUnknownPrincipal) {
		return nil, nil
	}
	if err != nil {
		return nil, unavailable(err)
	}
	return ids, nil
}
