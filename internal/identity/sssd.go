package identity

import (
	"bytes"
	"context"
	"errors"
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

// storedIDMap is the installation's IDMap record, or the applied State's when
// the store does not answer, so a failed read moves nothing.
//
// ponytail: an Apply reads the record from the store outside its lock, so an
// Apply that read before a mint or a domain SID read wrote the record, and
// stores after that write applied it, serves the older record until the next
// Apply. Read it under the lock, or have the writes raise a counter the node
// applies on, if that window is seen to matter.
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
// holds no apply: under sssd, with an ad directory client, while none runs
// for that client and the SID it last read is not the stored one.
func (s *Server) startDomainSIDRead(st *State) {
	if !st.sssd() || st.dir == nil || st.Directory == nil || !st.Directory.IsAD() {
		return
	}
	if !st.dir.reading.CompareAndSwap(false, true) {
		return
	}
	if b := st.dir.knownSID(); b != nil {
		if v, err := decodeSID(b); err == nil && sid.FormatSID(v) == st.idMap.DomainSID {
			st.dir.reading.Store(false)
			return
		}
	}
	dc := st.dir
	s.sidReads.Add(1)
	go func() {
		defer s.sidReads.Done()
		defer dc.reading.Store(false)
		if s.sidRead != nil {
			defer s.sidRead()
		}
		s.refreshDomainSID(dc)
	}()
}

// refreshDomainSID reads dc's domain SID, off Apply's lock and under
// domainSIDBound, and on a SID unlike the stored one writes the IDMap record,
// clearing its past table, and applies a State holding it. A failed read
// leaves both; so does a read whose client is no longer the applied one.
func (s *Server) refreshDomainSID(dc *dirCache) {
	ctx, cancel := directory.Bounded(dc.life, s.deps.Clock, domainSIDBound, errDomainSIDBound)
	defer cancel()
	b, err := dc.domainSID(ctx)
	if err != nil {
		s.logger.Warn("identity: the directory's domain SID does not read; the stored one is kept", "error", err)
		return
	}
	v, err := decodeSID(b)
	if err != nil {
		s.logger.Warn("identity: the directory's domain SID does not decode; the stored one is kept", "error", err)
		return
	}
	read := sid.FormatSID(v)
	if cur := s.state.Load(); cur == nil || cur.dir != dc || cur.idMap.DomainSID == read {
		return
	}
	if err := s.deps.Store.Minter().SetIDMapDomainSID(ctx, read); err != nil {
		s.logger.Warn("identity: the directory's domain SID does not store", "sid", read, "error", err)
		return
	}
	s.updateIDMap(func(m *entity.IDMap) bool {
		if m.DomainSID == read {
			return false
		}
		*m = entity.IDMap{DomainSID: read}
		return true
	})
}

// raisePastTable applies the past-table RIDs a mint stored: each k raised to
// its RID when that is higher.
func (s *Server) raisePastTable(past map[uint32]uint32) {
	if len(past) == 0 {
		return
	}
	s.updateIDMap(func(m *entity.IDMap) bool {
		raised := false
		for k, rid := range past {
			if old, ok := m.PastTable[k]; !ok || rid > old {
				if m.PastTable == nil {
					m.PastTable = map[uint32]uint32{}
				}
				m.PastTable[k], raised = rid, true
			}
		}
		return raised
	})
}

// updateIDMap applies, under Apply's lock, a State that is the current one
// with its IDMap record changed by change and its plan built again, under a
// new serial; nothing when change reports no change or no State is applied.
func (s *Server) updateIDMap(change func(*entity.IDMap) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.state.Load()
	if cur == nil || !cur.sssd() {
		return
	}
	st := *cur
	st.idMap.PastTable = maps.Clone(cur.idMap.PastTable)
	if !change(&st.idMap) {
		return
	}
	st.plan = idmap.SourcePlan(st.Settings.IDSource, st.idMap)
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
	pl := st.idPlan()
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
	pr := s.deps.Store.Principals()
	if !st.inSpan(n) {
		p, ok, err := byNumber(ctx, pr, scheme, n)
		if err != nil || !ok {
			return entity.Principal{}, false, err
		}
		return s.holdsNamed(ctx, st, p, scheme, n)
	}
	want, ok := st.formulaSID(n)
	if !ok {
		return entity.Principal{}, false, nil
	}
	p, err := found(pr.ByProtocolID(ctx, entity.ProtocolID{Scheme: entity.SchemeSID, Value: string(want)}))
	switch {
	case err == nil:
		return s.holdsNamed(ctx, st, p, scheme, n)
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
	return s.holdsNamed(ctx, st, p, scheme, n)
}

// holdsNamed is p when its record holds n in scheme and namedBy takes it.
func (s *Server) holdsNamed(ctx context.Context, st *State, p entity.Principal, scheme entity.ProtocolScheme, n uint32) (entity.Principal, bool, error) {
	ids, err := s.idsOf(ctx, p)
	if err != nil {
		return entity.Principal{}, false, err
	}
	v, ok := spellingOf(ids, scheme)
	if !ok || v != strconv.FormatUint(uint64(n), 10) || !st.namedBy(ids, n) {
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
