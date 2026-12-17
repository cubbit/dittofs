package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cubbit/dittofs/internal/identity/directory"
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
}

// maxNFS4Domain is a DNS name's length in bytes, the longest domain
// identity.nfs4_domain takes.
const maxNFS4Domain = 253

// maxNetBIOSName is a NetBIOS name's length in bytes; the sixteenth byte of
// the wire name is its suffix, never the installation's to choose.
const maxNetBIOSName = 15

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
// reaches entity.NoID, 4294967295, or is at or below the uid or the gid
// counter's high-water mark: the counters never fall, so the next uid or gid,
// past the mark, would lie past the high end, and every later create drawing
// one would fail. A write of
// netbios_name is refused when it equals the directory record's NetBIOS
// domain, read tracked. A write of any other key passes unread, so a range
// already used up never refuses one.
//
// decision: the NoID bound is checked at the write only, never in Validate,
// which also runs at every read: a range stored before the bound existed
// then still reads, and the store's allocator never draws NoID from it.
// Withdraw it, moving the bound into Validate, once no stored range can end
// at NoID.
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
	if w.Key == KeyNetBIOSName {
		domain, _, err := settingString(tx, KeyNetBIOSDomain)
		if err != nil {
			return err
		}
		return checkNetBIOS(w, s.NetBIOSName, KeyNetBIOSDomain, domain)
	}
	if w.Key != "identity.id_range" {
		return nil
	}
	if s.IDRange.Hi >= entity.NoID {
		return w.Refuse(fmt.Sprintf("high end %d reaches %d, (uid_t)-1, which is no principal's uid or gid; set a high end below it",
			s.IDRange.Hi, entity.NoID))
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
	return nil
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

// checkDirectory is the directory section's write check: a write of the
// record's NetBIOS domain reads identity.netbios_name in the write's
// transaction, tracked, and refuses a domain equal to it.
func checkDirectory(tx entity.ControlPlaneTx, w settings.Write, r directory.Record) error {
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

// Validate refuses a range whose low end is above its high end, a negative
// stale grace, a NetBIOS name that is empty, longer than 15 bytes or holds a
// byte outside [A-Z0-9-], and an NFSv4 domain validNFS4Domain refuses, each
// error opening with the field's name and a colon, by which the settings
// check names the field's own key in its refusal.
func (s Settings) Validate() error {
	if s.IDRange.Lo > s.IDRange.Hi {
		return fmt.Errorf("id_range: low end %d above high end %d", s.IDRange.Lo, s.IDRange.Hi)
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
	return nil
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
	if len(n) > maxNetBIOSName {
		return fmt.Errorf("%q is longer than %d bytes", n, maxNetBIOSName)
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
