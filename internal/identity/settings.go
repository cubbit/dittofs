package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/identity/idmap"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/settings"
)

// Settings is the identity section, the installation's identity.* keys.
type Settings struct {
	// IDRange is the span a uid or gid missing from a created principal is
	// allocated from. A change applies to the next allocation and moves no
	// existing ID.
	IDRange entity.IDRange `json:"id_range" class:"live"`
	// NTLM is whether NTLMv2 sign-in is accepted.
	NTLM bool `json:"ntlm" class:"live"`
	// NetBIOSName is the installation's own NetBIOS name, which an SMB
	// CHALLENGE advertises as its computer name.
	NetBIOSName string `json:"netbios_name" class:"live"`
	// Keytab names the keytab, a Secret of kind keytab, never the keytab
	// itself. Its versions reach the server as State.Keytab.
	Keytab entity.SecretRef `json:"keytab" class:"live"`
	// DirectoryStaleGrace is how long past its 5-minute TTL a directory
	// answer may be served while the directory fails; 0 serves none.
	DirectoryStaleGrace time.Duration `json:"directory_stale_grace" class:"live"`
	// NFS4Domain is the domain of NFSv4 owner strings, name@domain. Empty
	// is the default, derived at each Apply: the first realm of the
	// keytab's current version in lower case, else localdomain.
	NFS4Domain string `json:"nfs4_domain" class:"live"`
	// IDSource is where a directory principal's uid and gid come from, and
	// the sssd source's range, slices and pins. A change applies to the next
	// mint and moves no existing ID.
	IDSource identity.IDSource `json:"id_source" class:"live"`
}

// maxNFS4Domain is a DNS name's length in bytes, the longest domain
// identity.nfs4_domain takes.
const maxNFS4Domain = 253

// defaultSettings is the section's value where no row sets a key.
func defaultSettings() Settings {
	return Settings{
		IDRange: entity.DefaultIDRange,
		// decision: NTLM is on by default. Workgroup deployments with local users
		// have no KDC, and SMB clients outside a domain fall back to NTLM. A
		// deployment with Kerberos everywhere turns it off. Revisit the default
		// once local users are shown to be rare (RFC 18 section 3.5).
		NTLM:                true,
		NetBIOSName:         "DITTOFS",
		DirectoryStaleGrace: 15 * time.Minute,
		IDSource:            identity.DefaultIDSource(),
	}
}

// SectionName is the identity section's prefix in the settings table.
const SectionName = "identity"

// Section declares the identity section for the node's settings table.
// identity.ntlm and identity.keytab are written by admin only (RFC 13
// Appendix B), while the section's other keys stay an operator's.
func Section() settings.Section {
	return settings.Of(SectionName, settings.At(entity.ScopeInstallation), defaultSettings(),
		settings.KeyRole("NTLM", entity.RoleAdmin),
		settings.KeyRole("Keytab", entity.RoleAdmin),
		settings.SecretRef("Keytab", entity.SecretKeytab),
		settings.CheckTx(checkSettings))
}

// SettingsOf is the identity section in snap as node reads it, or the
// section's refusal when the walk refused a row of it.
func SettingsOf(snap *settings.Snapshot, node entity.NodeID) (Settings, error) {
	return settings.Get[Settings](snap, SectionName, node)
}

// DirectorySectionName is the identity.directory section's prefix.
const DirectorySectionName = "identity.directory"

// DirectoryBindCredentialKey is the key of the directory record's
// bind_credential setting, and the key of the bind credential secret's
// owner: RFC 16 §2.3, a setting's owner is always its scope and key.
const DirectoryBindCredentialKey = DirectorySectionName + ".bind_credential"

// DirectoryOf is the identity.directory section in snap as node reads it:
// nil when no row of it is stored, which is no directory, or the section's
// refusal when the walk refused a row of it or the record it holds.
func DirectoryOf(snap *settings.Snapshot, node entity.NodeID) (*directory.Record, error) {
	if !snap.Stored(DirectorySectionName) {
		return nil, nil
	}
	r, err := settings.Get[directory.Record](snap, DirectorySectionName, node)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// checkSettings is the identity section's write check, run inside the
// write's transaction on the section the write leaves. A write of id_range,
// a put or a delete back to the default, is refused when the range's high end
// is at or below the uid or the gid counter's high-water mark: the counters
// never fall, so the next uid or gid, past the mark, would lie past the high
// end, and every later create drawing one would fail. It is refused too when
// it would leave a directory principal's uid or gid inside the current range
// and outside the new one (checkOrphans). A write of id_range or id_source
// runs the id_source rules that read another key (checkIDSource), and one of
// id_source is refused 409 while an installation.remap-ids that is not a dry
// run runs (remapRunning). A write of netbios_name is refused when it equals the directory record's NetBIOS
// domain, read tracked. A write of any other key passes unread, so a range
// already used up never refuses one.
//
// decision: the marks are checked at the write only, never again at Apply,
// since a second answer read later could refuse a range the write committed
// and leave the API's range and the server's apart. The check is advisory
// against a create that read the previous range before the write committed:
// that create can still raise a counter past the new high end, and the next
// create then fails as from an exhausted range until the range is widened.
// Making it exact would take every create carrying the settings generation it
// read its range at, conflicting with every setting change; worth it only if
// such a race is ever seen outside a test.
func checkSettings(tx entity.ControlPlaneTx, w settings.Write, s Settings) error {
	switch w.Key {
	case KeyNetBIOSName:
		domain, _, err := settingString(tx, KeyNetBIOSDomain)
		if err != nil {
			return err
		}
		return checkNetBIOS(w, s.NetBIOSName, KeyNetBIOSDomain, domain)
	case identity.IDSourceSetting:
		if err := remapRunning(tx); err != nil {
			return err
		}
		return checkIDSource(tx, w, s)
	case entity.IDRangeSetting:
	default:
		return nil
	}
	uid, gid, err := tx.IDHighWater()
	if err != nil {
		return fmt.Errorf("identity: read the ID high-water marks: %w", err)
	}
	for _, m := range []struct {
		kind string
		mark uint32
	}{{"uid", uid}, {"gid", gid}} {
		if s.IDRange.Hi <= m.mark {
			return w.Refuse(fmt.Sprintf("high end %d is at or below the last %s allocated, %d, "+
				"so no further %s could be drawn from it; set a high end above %d",
				s.IDRange.Hi, m.kind, m.mark, m.kind, m.mark))
		}
	}
	if err := checkOrphans(tx, w, s.IDRange); err != nil {
		return err
	}
	return checkIDSource(tx, w, s)
}

// checkOrphans refuses a write of id_range, a put or a delete, that would
// leave a directory principal's uid or gid inside the current range and
// outside next, naming the principal: under sssd such a number outside the
// span names its principal only inside the range. It reads the stored range
// and every holder inside it, tracked, so a principal given such a number
// concurrently makes the write retry; a holder whose number next still
// covers is not judged.
func checkOrphans(tx entity.ControlPlaneTx, w settings.Write, next entity.IDRange) error {
	cur, err := storedIDRange(tx)
	if err != nil {
		return err
	}
	for _, scheme := range []entity.ProtocolScheme{entity.SchemeUID, entity.SchemeGID} {
		for p, err := range tx.HeldIn(scheme, cur.Lo, cur.Hi) {
			if err != nil {
				return fmt.Errorf("identity: read the %s holders in [%d, %d]: %w", scheme, cur.Lo, cur.Hi, err)
			}
			name, n, dir, err := directoryHolder(tx, p, scheme)
			if err != nil {
				return err
			}
			if !dir || next.Lo <= n && n <= next.Hi {
				continue
			}
			return w.Refuse(fmt.Sprintf("the directory principal %s holds %s %d, inside the current range [%d, %d] "+
				"and outside [%d, %d], where under sssd it would name no one; keep the range covering it",
				name, scheme, n, cur.Lo, cur.Hi, next.Lo, next.Hi))
		}
	}
	return nil
}

// storedIDRange is the stored id_range, read tracked, or the default where
// no row sets it.
func storedIDRange(tx entity.ControlPlaneTx) (entity.IDRange, error) {
	row, found, err := tx.Setting(entity.SettingScope{Kind: entity.ScopeInstallation}, entity.IDRangeSetting)
	if err != nil || !found {
		return entity.DefaultIDRange, err
	}
	var r entity.IDRange
	if err := json.Unmarshal(row.Value, &r); err != nil {
		return r, fmt.Errorf("identity: read %s: %w", entity.IDRangeSetting, err)
	}
	return r, nil
}

// directoryHolder is p's name, or its ID when it has none, its number in
// scheme, and whether it is a directory principal; read tracked. A holder
// the index names and no record holds is an error, never skipped, since a
// skipped one could be a directory principal the write orphans.
func directoryHolder(tx entity.ControlPlaneTx, p entity.Principal, scheme entity.ProtocolScheme) (name string, n uint32, dir bool, err error) {
	var ids entity.ProtocolIDs
	var found bool
	if p.Kind == entity.PrincipalGroup {
		var g entity.Group
		g, found, err = tx.Group(p)
		name, ids = g.Name, g.IDs
	} else {
		var u entity.User
		u, found, err = tx.User(p)
		name, ids = u.Name, u.IDs
	}
	if err != nil {
		return "", 0, false, err
	}
	if !found {
		return "", 0, false, fmt.Errorf("identity: the %s index names %s, which no record holds", scheme, p.ID)
	}
	if name == "" {
		name = p.ID.String()
	}
	for _, id := range ids {
		switch id.Scheme {
		case scheme:
			v, err := strconv.ParseUint(id.Value, 10, 32)
			if err != nil {
				return "", 0, false, fmt.Errorf("identity: %s holds %s %q, no number: %w", name, scheme, id.Value, err)
			}
			n = uint32(v)
		case entity.SchemeDir:
			dir = true
		}
	}
	return name, n, dir, nil
}

// checkIDSource refuses, under sssd, an id_range overlapping the span
// [range_min, range_max), no directory record, or one of schema rfc2307,
// whose directory has no domain SID to map. It runs every rule on a write of
// id_source and of id_range, which s holds both of, each read tracked by the
// section's own check; the directory record's address and schema are read
// tracked here, so a record removed or changed concurrently makes the write
// retry.
// checkDirectory runs the same rule from the record's side.
func checkIDSource(tx entity.ControlPlaneTx, w settings.Write, s Settings) error {
	if _, _, on := s.IDSource.Span(); !on {
		return nil
	}
	_, dir, err := tx.Setting(entity.SettingScope{Kind: entity.ScopeInstallation}, KeyDirectoryAddress)
	if err != nil {
		return err
	}
	schema, _, err := settingString(tx, KeyDirectorySchema)
	if err != nil {
		return err
	}
	if msg := sssdRule(s, dir, schema); msg != "" {
		return w.Refuse(msg)
	}
	return nil
}

// sssdRule is the refusal of the first of id_source's rules across keys that
// s breaks under sssd, "" for none or another source: an id_range
// overlapping the span [range_min, range_max), no directory record (dir
// false), or a record of schema rfc2307, whose directory has no domain SID
// to map. The write checks and Apply run it alike (RFC 13 §6).
func sssdRule(s Settings, dir bool, schema string) string {
	lo, hi, on := s.IDSource.Span()
	switch r := s.IDRange; {
	case !on:
		return ""
	case uint64(r.Lo) < hi && uint64(r.Hi) >= lo:
		return fmt.Sprintf("id_range [%d, %d] overlaps the sssd span [%d, %d) of id_source, "+
			"so an allocated ID could land in a slice; keep the two apart", r.Lo, r.Hi, lo, hi)
	case !dir:
		return "source sssd maps SIDs of the directory's domain, and no directory record is stored"
	case schema == directory.SchemaRFC2307:
		return fmt.Sprintf("source sssd maps SIDs, and %s is %s, whose directory has no domain SID",
			KeyDirectorySchema, directory.SchemaRFC2307)
	}
	return ""
}

// DirectorySection declares the identity.directory section, the directory
// record, which only an admin writes, whole, its bind password a Secret named
// by reference. Address has no default, so a snapshot holding a row of the
// section but no address is refused rather than validated as an empty one.
//
// decision: a section with no rows is no directory, State.Directory nil, and
// the reader that fills the State maps it so: the declared default is never
// decoded or validated alone, since an empty address fails Validate. Overturned
// if the settings read ever validates a section with no rows from its default.
func DirectorySection() settings.Section {
	return settings.Of(DirectorySectionName, settings.At(entity.ScopeInstallation),
		directory.Record{Schema: directory.SchemaAD},
		settings.Required("Address"),
		settings.WriteRole(entity.RoleAdmin),
		settings.SecretRef("BindCredential", entity.SecretDirectoryCredential),
		settings.CheckTx(checkDirectory))
}

// KeytabKey is the installation setting naming the keytab, and the key of
// the keytab secret's owner, which the API seals it under and the node opens
// it by. It is pkg/identity's, which the API reads without this package.
const KeytabKey = identity.KeytabSetting

// The two keys the NetBIOS rule relates, one in each identity section.
const (
	KeyNetBIOSName   = identity.NetBIOSNameSetting
	KeyNetBIOSDomain = "identity.directory.netbios_domain"
)

// The directory record's keys identity.id_source's rules read, and its realm's.
const (
	KeyDirectoryAddress = DirectorySectionName + ".address"
	KeyDirectorySchema  = DirectorySectionName + ".schema"
	KeyDirectoryRealm   = DirectorySectionName + ".realm"
)

// checkDirectory is the directory section's write check: a write of any key
// of the record is refused 409 while an installation.remap-ids that is not a
// dry run runs (remapRunning), and reads identity.id_source tracked and, under sssd, refuses a
// record of schema rfc2307, whose directory has no domain SID to map; a write
// of the record's NetBIOS domain reads identity.netbios_name in the write's
// transaction, tracked, and refuses a domain equal to it. A write that leaves
// the realm or the NetBIOS domain empty is refused while the installation is
// joined, as a join is refused without them (unnamedDomain).
//
// decision: a delete of the record under sssd is not judged here, since no
// write removes the record: its address is Required and Record.Validate
// refuses an empty one, so the section's own check refuses a delete of it
// before this runs, whatever id_source holds. The refusal is ErrRequired
// naming identity.directory.address, not the ErrInvalid a rule of this
// check would give. Refuse a record left with no
// address here if a section with no rows ever passes that check.
func checkDirectory(tx entity.ControlPlaneTx, w settings.Write, r directory.Record) error {
	if err := remapRunning(tx); err != nil {
		return err
	}
	src, err := identity.StoredIDSource(tx)
	if err != nil {
		return err
	}
	if src.Source == identity.SourceSSSD && r.Schema == directory.SchemaRFC2307 {
		return w.Refuse(fmt.Sprintf("schema %s has no domain SID, and %s is sssd, which maps SIDs",
			directory.SchemaRFC2307, identity.IDSourceSetting))
	}
	if w.Key == KeyDirectoryRealm && r.Realm == "" || w.Key == KeyNetBIOSDomain && r.NetBIOSDomain == "" {
		in, err := tx.Installation()
		if err != nil {
			return err
		}
		if in.Join.Joined {
			return w.Refuse("cannot be empty while the installation is joined, as " + in.Join.Account +
				": a domain user's sign-in is matched against it")
		}
	}
	if w.Key != KeyNetBIOSDomain {
		return nil
	}
	name, found, err := settingString(tx, KeyNetBIOSName)
	if err != nil {
		return err
	}
	if !found {
		name = defaultSettings().NetBIOSName
	}
	return checkNetBIOS(w, r.NetBIOSDomain, KeyNetBIOSName, name)
}

// checkNetBIOS refuses w, writing value, when value equals otherValue, the
// stored value of the key other, with ASCII letters folded, as Apply refuses the two in one State: a local
// NTLMv2 sign-in's domain would name both the installation and the directory.
// Each side's write runs it against the other's stored value, so a write of
// either is refused, naming the other.
func checkNetBIOS(w settings.Write, value, other, otherValue string) error {
	if !equalFoldASCII(value, otherValue) {
		return nil
	}
	return w.Refuse(fmt.Sprintf("%q is %s %q, ASCII letters folded; the installation's NetBIOS name "+
		"and the directory's NetBIOS domain must differ", value, other, otherValue))
}

// settingString is the string the installation's row of key holds, read
// tracked in tx; false when no row is stored.
func settingString(tx entity.ControlPlaneTx, key string) (string, bool, error) {
	row, found, err := tx.Setting(entity.SettingScope{Kind: entity.ScopeInstallation}, key)
	if err != nil || !found {
		return "", false, err
	}
	var v string
	if err := json.Unmarshal(row.Value, &v); err != nil {
		return "", false, fmt.Errorf("identity: read %s: %w", key, err)
	}
	return v, true, nil
}

// Validate refuses a range whose low end is above its high end or whose high
// end is entity.NoID, which no principal may hold, a negative
// stale grace, a NetBIOS name that is empty, longer than 15 bytes or holds a
// byte outside [A-Z0-9-], and an NFSv4 domain validNFS4Domain refuses, each
// error opening with the field's name and a colon, by which the settings
// check names the field's own key in its refusal.
func (s Settings) Validate() error {
	if s.IDRange.Lo > s.IDRange.Hi {
		return fmt.Errorf("id_range: low end %d above high end %d", s.IDRange.Lo, s.IDRange.Hi)
	}
	if s.IDRange.Hi == entity.NoID {
		return fmt.Errorf("id_range: high end %d is (uid_t)-1, which no principal may hold", s.IDRange.Hi)
	}
	if s.DirectoryStaleGrace < 0 {
		return fmt.Errorf("directory_stale_grace: %v is negative", s.DirectoryStaleGrace)
	}
	if err := validNetBIOSName(s.NetBIOSName); err != nil {
		return fmt.Errorf("netbios_name: %w", err)
	}
	if err := validNFS4Domain(s.NFS4Domain); err != nil {
		return fmt.Errorf("nfs4_domain: %w", err)
	}
	if err := validIDSource(s.IDSource); err != nil {
		return fmt.Errorf("id_source: %w", err)
	}
	return nil
}

// validIDSource is every rule of id_source that reads no other key, each
// error opening with the field it names and a colon: a source other than
// attributes or sssd; a domain that is not a domain SID or is listed twice;
// what Params.Valid refuses; a pin whose key is not a slice key under
// range_size and helpers, or names a domain a non-empty domains does not
// list; and what PinConflict refuses, two pins on one slice among it. Each
// holds whatever the source, since the fields are kept under attributes.
func validIDSource(s identity.IDSource) error {
	if s.Source != identity.SourceAttributes && s.Source != identity.SourceSSSD {
		return fmt.Errorf("source: %q is neither %s nor %s", s.Source, identity.SourceAttributes, identity.SourceSSSD)
	}
	for i, d := range s.Domains {
		switch {
		case !idmap.CanonicalSID(d):
			return fmt.Errorf("domains: %q is not a domain SID, S-1-5-21- and three sub-authorities", d)
		case slices.Contains(s.Domains[:i], d):
			return fmt.Errorf("domains: %s is listed twice", d)
		}
	}
	p := idmap.SourceParams(s, nil)
	if err := p.Valid(); err != nil {
		return err
	}
	// Valid runs before the pin keys are parsed and before PinConflict on
	// purpose: ParseKey divides by range_size, and PinConflict assumes a
	// valid range.
	for _, key := range slices.Sorted(maps.Keys(s.Slices)) {
		k, ok := idmap.ParseKey(key, s.RangeSize, s.Helpers)
		switch {
		case !ok:
			return fmt.Errorf("slices: %q is not a slice key: a domain SID, or one followed by k * range_size for k from 1 to %d", key, s.Helpers)
		case len(s.Domains) > 0 && !slices.Contains(s.Domains, k.Domain):
			return fmt.Errorf("slices: the pin of %s names %s, which domains does not list", key, k.Domain)
		}
	}
	// Two pins on one slice are each in the other's cluster, which
	// PinConflict refuses.
	return idmap.PinConflict(p)
}

// validNFS4Domain refuses a set domain longer than 253 bytes or holding a
// byte outside [A-Za-z0-9.-]; empty is the derived default. So a domain never
// holds '@', at whose last occurrence an owner string splits.
func validNFS4Domain(d string) error {
	if len(d) > maxNFS4Domain {
		return fmt.Errorf("%q is longer than %d bytes", d, maxNFS4Domain)
	}
	for i := range len(d) {
		c := d[i]
		letter, digit := 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z', '0' <= c && c <= '9'
		if !letter && !digit && c != '-' && c != '.' {
			return fmt.Errorf("%q holds %q, outside [A-Za-z0-9.-]", d, c)
		}
	}
	return nil
}

// validNetBIOSName refuses a NetBIOS name that is empty, longer than 15
// bytes or holds a byte outside [A-Z0-9-], the rule identity.netbios_name
// and a join's computer account name both keep.
func validNetBIOSName(n string) error {
	if n == "" {
		return errors.New("empty")
	}
	if len(n) > directory.MaxNetBIOSName {
		return fmt.Errorf("%q is longer than %d bytes", n, directory.MaxNetBIOSName)
	}
	for i := range len(n) {
		c := n[i]
		upper, digit := 'A' <= c && c <= 'Z', '0' <= c && c <= '9'
		if !upper && !digit && c != '-' {
			return fmt.Errorf("%q holds %q, outside [A-Z0-9-]", n, c)
		}
	}
	return nil
}
