package identity

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/cubbit/dittofs/internal/identity/idmap"
	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/health"
)

// conditionIDSourceCollision is raised while the sssd ID source gives some
// principal of the directory's domain no formula ID that the installation
// could otherwise judge (RFC 18 §4.7, §9.2).
const conditionIDSourceCollision = "id_source_collision"

// maxNamedCollisions is the most keys in collision the condition names, the
// first by key order; it counts them all.
const maxNamedCollisions = 16

// maxNamedShared and maxNamedHolders bound what the condition names of each
// key: the first shared slices of its cluster, and the first domains on each,
// counting the rest, so the Detail stays a few KB however full the ring.
const (
	maxNamedShared  = 4
	maxNamedHolders = 4
)

// idSourceConditions appends id_source_collision under sssd while any reason
// holds: keys of the directory's domain in collision, counted, the first 16
// named with their slice and their cluster's first shared slices; the
// directory's domain unlisted; the reason its domain SID gives no formula ID;
// the highest stored RID past helpers secondary slices, from the IDMap record.
//
// decision: the condition is built at each read from the applied State's plan
// and IDMap, rebuilt at each apply, at a new domain SID and at each mint of a
// past-table RID, and from the SID the directory client holds, which its read
// sets with no new State; nothing else moves it. Building it reads the plan's
// count and its first 16 keys, kept sorted at the plan's build.
func (s *Server) idSourceConditions(dst []health.Condition) []health.Condition {
	st := s.state.Load()
	if !st.sssd() {
		return dst
	}
	var reasons []string
	pl := st.plan
	if n, named := pl.Collisions(maxNamedCollisions); n > 0 {
		reasons = append(reasons, collisionsReason(n, named))
	}
	if pl.Unlisted() {
		reasons = append(reasons, "the directory's domain "+pl.Domain()+" is not listed in domains")
	}
	if r := st.domainSIDReason(); r != "" {
		reasons = append(reasons, r)
	}
	if rid := highestPastRID(st.idMap.PastTable, st.Settings.IDSource.Helpers); rid > 0 {
		reasons = append(reasons, fmt.Sprintf("RID %d of %s lies past the %d secondary slices", rid, st.idMap.DomainSID, st.Settings.IDSource.Helpers))
	}
	if len(reasons) == 0 {
		return dst
	}
	return append(dst, health.Condition{
		Name:    conditionIDSourceCollision,
		Subject: health.Subject{Scope: health.ScopeNode},
		Detail:  strings.Join(reasons, "; "),
	})
}

// collisionsReason counts n keys in collision and names those of named, each
// as "KEY on slice S sharing X (D, E), Y (its own keys)", its first
// maxNamedShared shared slices and their first maxNamedHolders domains, each
// slice's domains in parentheses so they never run into the next key.
func collisionsReason(n int, named []idmap.Collision) string {
	var b strings.Builder
	noun := "keys"
	if n == 1 {
		noun = "key"
	}
	fmt.Fprintf(&b, "%d slice %s in collision", n, noun)
	if n > len(named) {
		fmt.Fprintf(&b, ", the first %d by key", len(named))
	}
	b.WriteString(": ")
	for i, c := range named {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s on slice %d", c.Key, c.Slice)
		for j, sh := range c.Shared[:min(len(c.Shared), maxNamedShared)] {
			if j == 0 {
				b.WriteString(" sharing ")
			} else {
				b.WriteString(", ")
			}
			holders := "its own keys"
			if len(sh.Holders) > 0 {
				holders = strings.Join(sh.Holders[:min(len(sh.Holders), maxNamedHolders)], ", ")
				if more := len(sh.Holders) - maxNamedHolders; more > 0 {
					holders += fmt.Sprintf(" and %d more", more)
				}
			}
			b.WriteString(strconv.FormatUint(sh.Slice, 10) + " (" + holders + ")")
		}
		if more := len(c.Shared) - maxNamedShared; more > 0 {
			fmt.Fprintf(&b, " and %d more shared slices", more)
		}
	}
	return b.String()
}

// highestPastRID is the highest RID past maps to a k above helpers; 0 when
// none is, which no such RID can be: its k above helpers puts it at
// (helpers + 1) * range_size or more.
func highestPastRID(past map[uint32]uint32, helpers uint64) (top uint32) {
	for k, rid := range past {
		if uint64(k) > helpers {
			top = max(top, rid)
		}
	}
	return top
}

// domainSIDReason says why the directory's domain SID gives st no formula
// ID, or "" when it gives them: the SID the client read is not a domain SID,
// which clears the IDMap record; it does not decode, which is not tried
// again; it differs from the record's, which the plan still maps, until its
// store succeeds; or none has been read since this node started and the
// record holds none.
//
// decision: a record holding a SID while the client has read none since
// start gives no reason, though the directory may have moved to another
// domain: a mint reads and stores the SID before it judges a number
// (mintDir), so only a claim meets the stale plan, and a restarted node's
// record is almost always its own domain's. Overturned if a claim's answer
// under a stale plan can reach a client before any mint.
//
// decision: no reason covers a missing or rfc2307 directory, whose domain SID
// is never read, because sssd refuses both at the settings write and at the
// apply (sssdRule). Overturned if sssd ever runs without an ad directory.
func (st *State) domainSIDReason() string {
	var b []byte
	if st.dir != nil {
		b = st.dir.knownSID()
	}
	if b == nil {
		if st.idMap.DomainSID != "" {
			return ""
		}
		return "the directory's domain SID has not been read since this node started"
	}
	v, err := decodeSID(b)
	if err != nil {
		return fmt.Sprintf("the directory's domain SID %x does not decode", b)
	}
	read := sid.FormatSID(v)
	switch {
	case !idmap.CanonicalSID(read):
		return "the directory's domain SID " + read + " is not a domain SID, so no principal of it gets a formula ID"
	case read != st.idMap.DomainSID:
		held := st.idMap.DomainSID
		if held == "" {
			held = "none"
		}
		return "the directory's domain SID " + read + " is read but not yet stored; the plan maps " + held
	}
	return ""
}
