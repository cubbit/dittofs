package identity

import (
	"fmt"
	"maps"
	"slices"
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

// idSourceConditions appends id_source_collision under sssd while any reason
// holds: keys of the directory's domain in collision, counted, the first 16
// named with their slice and their cluster's shared slices; the directory's
// domain unlisted; its domain SID never read, or not a domain SID; the
// highest stored RID past helpers secondary slices, from the IDMap record.
//
// decision: the condition is built from the applied State's plan and IDMap
// at each read rather than kept, since the State is rebuilt at each apply, at
// a new domain SID and at each mint of a past-table RID, the moments the RFC
// recomputes it; nothing else moves it. Overturned if building it costs more
// than a reconcile pass can spend, as a helpers near its ceiling could.
//
// ponytail: each status read walks every key of the domain's plan and sorts
// the collisions, helpers + 1 keys at most. Keep the reasons on the State at
// those three moments if a profile shows Conditions under a large helpers.
func (s *Server) idSourceConditions(dst []health.Condition) []health.Condition {
	st := s.state.Load()
	if !st.sssd() {
		return dst
	}
	var reasons []string
	pl := st.plan
	if cs := pl.Collisions(); len(cs) > 0 {
		reasons = append(reasons, collisionsReason(cs))
	}
	if pl.Unlisted() {
		reasons = append(reasons, "the directory's domain "+pl.Domain()+" is not listed in domains")
	}
	if r := st.domainSIDReason(); r != "" {
		reasons = append(reasons, r)
	}
	if rid, ok := highestPastRID(st.idMap.PastTable, st.Settings.IDSource.Helpers); ok {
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

// collisionsReason counts cs and names the first maxNamedCollisions, each as
// "KEY on slice S sharing X with D, E and Y with its own keys".
func collisionsReason(cs []idmap.Collision) string {
	var b strings.Builder
	noun := "keys"
	if len(cs) == 1 {
		noun = "key"
	}
	fmt.Fprintf(&b, "%d slice %s in collision", len(cs), noun)
	named := cs
	if len(cs) > maxNamedCollisions {
		named = cs[:maxNamedCollisions]
		fmt.Fprintf(&b, ", the first %d by key", maxNamedCollisions)
	}
	b.WriteString(": ")
	for i, c := range named {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s on slice %d", c.Key, c.Slice)
		for j, sh := range c.Shared {
			if j == 0 {
				b.WriteString(" sharing ")
			} else {
				b.WriteString(" and ")
			}
			holders := "its own keys"
			if len(sh.Holders) > 0 {
				holders = strings.Join(sh.Holders, ", ")
			}
			b.WriteString(strconv.FormatUint(sh.Slice, 10) + " with " + holders)
		}
	}
	return b.String()
}

// highestPastRID is the highest RID past maps to a k above helpers; false
// when none is.
func highestPastRID(past map[uint32]uint32, helpers uint64) (uint32, bool) {
	var top uint32
	found := false
	for _, k := range slices.Sorted(maps.Keys(past)) {
		if uint64(k) > helpers && (!found || past[k] > top) {
			top, found = past[k], true
		}
	}
	return top, found
}

// domainSIDReason says why st gives no formula ID from the directory's
// domain SID, or "" when it gives them: the read SID is not a domain SID,
// which clears the IDMap record (dirSIDNotDomain); it does not decode, which
// is not tried again; it is read but not yet stored; or it has never been
// read.
//
// decision: no reason covers a missing or rfc2307 directory, whose domain SID
// is never read, because sssd refuses both at the settings write and at the
// apply (sssdRule). Overturned if sssd ever runs without an ad directory.
func (st *State) domainSIDReason() string {
	var b []byte
	if st.dir != nil {
		b = st.dir.knownSID()
	}
	v, err := decodeSID(b)
	switch {
	case st.dirSIDNotDomain():
		return "the directory's domain SID " + sid.FormatSID(v) + " is not a domain SID, so no principal of it gets a formula ID"
	case st.idMap.DomainSID != "":
		return ""
	case b == nil:
		return "the directory's domain SID has never been read"
	case err != nil:
		return fmt.Sprintf("the directory's domain SID %x does not decode", b)
	}
	return "the directory's domain SID " + sid.FormatSID(v) + " is read but not yet stored"
}
