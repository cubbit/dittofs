package settings

import (
	"encoding/json"
	"math"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The defaults are RFC 13 Appendix B's adapter rows, and they validate.
func TestDefaultsAreRFC13s(t *testing.T) {
	common := Adapter{
		DrainTimeout:     90 * time.Second,
		IdleTimeout:      15 * time.Minute,
		WriteTimeout:     60 * time.Second,
		HandshakeTimeout: 30 * time.Second,
		ReadTimeout:      30 * time.Second,
	}
	nfsCommon, smbCommon := common, common
	nfsCommon.Port, smbCommon.Port = 12049, 12445
	wantNFS := NFS{
		Adapter:  nfsCommon,
		TLS:      TLS{Mode: "off"},
		Versions: VersionRange{Min: "3", Max: "4.2"},
		ImplID:   ImplID{Domain: "dittofs.io", Name: "DittoFS"},
	}
	wantSMB := SMB{
		Adapter:        smbCommon,
		Dialects:       VersionRange{Min: "2.1", Max: "3.1.1"},
		PendingTimeout: 10 * time.Minute,
		RecallTimeout:  60 * time.Second,
	}
	if got := DefaultNFS(); !reflect.DeepEqual(got, wantNFS) {
		t.Errorf("DefaultNFS() = %+v, want %+v", got, wantNFS)
	}
	if got := DefaultSMB(); !reflect.DeepEqual(got, wantSMB) {
		t.Errorf("DefaultSMB() = %+v, want %+v", got, wantSMB)
	}
	if err := DefaultNFS().Validate(); err != nil {
		t.Errorf("DefaultNFS().Validate(): %v", err)
	}
	if err := DefaultSMB().Validate(); err != nil {
		t.Errorf("DefaultSMB().Validate(): %v", err)
	}
}

// Every field read from a record names its key in a json tag; Addrs, which
// the node supplies, has no key (see TestNoRecordCarriesAddrs).
func TestEveryFieldNamesItsKey(t *testing.T) {
	var walk func(typ reflect.Type, path string)
	walk = func(typ reflect.Type, path string) {
		for i := range typ.NumField() {
			f := typ.Field(i)
			if f.Anonymous {
				walk(f.Type, path)
				continue
			}
			tag, ok := f.Tag.Lookup("json")
			if f.Name != "Addrs" && (!ok || tag == "" || tag == "-") {
				t.Errorf("%s%s has no json key", path, f.Name)
			}
			if f.Type.Kind() == reflect.Struct && f.Type.PkgPath() == typ.PkgPath() {
				walk(f.Type, path+f.Name+".")
			}
		}
	}
	walk(reflect.TypeFor[NFS](), "NFS.")
	walk(reflect.TypeFor[SMB](), "SMB.")
}

func validNFS() NFS {
	s := DefaultNFS()
	s.Addrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	return s
}

func validSMB() SMB {
	s := DefaultSMB()
	s.Addrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	return s
}

// Each invalid value is refused naming its field, never clamped or replaced.
func TestValidateRefusesNamingTheField(t *testing.T) {
	for _, s := range []Settings{validNFS(), validSMB()} {
		if err := s.Validate(); err != nil {
			t.Fatalf("%T.Validate() of valid settings: %v", s, err)
		}
	}
	nfs := func(f func(*NFS)) Settings { s := validNFS(); f(&s); return s }
	smb := func(f func(*SMB)) Settings { s := validSMB(); f(&s); return s }
	for _, c := range []struct {
		name, field string
		s           Settings
	}{
		{"nfs zero address", "Addrs[0]", nfs(func(s *NFS) { s.Addrs = []netip.Addr{{}} })},
		{"nfs duplicate address", "Addrs[1]", nfs(func(s *NFS) { s.Addrs = append(s.Addrs, s.Addrs[0]) })},
		{"nfs IPv4-mapped duplicate", "Addrs[1]", nfs(func(s *NFS) { s.Addrs = append(s.Addrs, netip.MustParseAddr("::ffff:127.0.0.1")) })},
		{"smb unspecified IPv4 beside a specific address", "Addrs[1]", smb(func(s *SMB) { s.Addrs = append(s.Addrs, netip.IPv4Unspecified()) })},
		{"smb specific address beside unspecified IPv6", "Addrs[1]", smb(func(s *SMB) {
			s.Addrs = []netip.Addr{netip.IPv6Unspecified(), netip.MustParseAddr("fd00::1")}
		})},
		{"nfs zero drain", "DrainTimeout", nfs(func(s *NFS) { s.DrainTimeout = 0 })},
		{"nfs negative idle", "IdleTimeout", nfs(func(s *NFS) { s.IdleTimeout = -time.Second })},
		{"smb zero write", "WriteTimeout", smb(func(s *SMB) { s.WriteTimeout = 0 })},
		{"smb zero handshake", "HandshakeTimeout", smb(func(s *SMB) { s.HandshakeTimeout = 0 })},
		{"nfs zero read", "ReadTimeout", nfs(func(s *NFS) { s.ReadTimeout = 0 })},
		{"nfs empty disabled op", "DisabledOperations[0]", nfs(func(s *NFS) { s.DisabledOperations = []string{""} })},
		{"smb repeated disabled op", "DisabledOperations[1]", smb(func(s *SMB) { s.DisabledOperations = []string{"READ", "READ"} })},
		{"nfs disabled op repeated in another case", "DisabledOperations[1]", nfs(func(s *NFS) { s.DisabledOperations = []string{"READ", "read"} })},
		{"nfs disabled op repeated with a dotted capital I", "DisabledOperations[1]", nfs(func(s *NFS) { s.DisabledOperations = []string{"WRITE", "WR\u0130TE"} })},
		{"nfs empty TLS mode", "TLS.Mode", nfs(func(s *NFS) { s.TLS.Mode = "" })},
		{"nfs cert with TLS off", "TLS.CertFile", nfs(func(s *NFS) { s.TLS.CertFile = "tls.crt" })},
		{"nfs key with TLS off", "TLS.KeyFile", nfs(func(s *NFS) { s.TLS.KeyFile = "tls.key" })},
		{"nfs CA with TLS off", "TLS.ClientCA", nfs(func(s *NFS) { s.TLS.ClientCA = "ca.crt" })},
		{"nfs require", "TLS.CertFile", nfs(func(s *NFS) { s.TLS.Mode = "require" })},
		{
			"nfs opportunistic with a certificate", "TLS.KeyFile",
			nfs(func(s *NFS) { s.TLS.Mode, s.TLS.CertFile = "opportunistic", "tls.crt" }),
		},
		{"smb zero pending", "PendingTimeout", smb(func(s *SMB) { s.PendingTimeout = 0 })},
		{"smb recall too long", "RecallTimeout", smb(func(s *SMB) { s.RecallTimeout = 35 * time.Second })},
		{"nfs version 2", "Versions.Min", nfs(func(s *NFS) { s.Versions.Min = "2" })},
		{"nfs version 4.3", "Versions.Max", nfs(func(s *NFS) { s.Versions.Max = "4.3" })},
		{"nfs versions inverted", "Versions.Max", nfs(func(s *NFS) { s.Versions = VersionRange{Min: "4.1", Max: "4.0"} })},
		{"smb dialect 2.0.2", "Dialects.Min", smb(func(s *SMB) { s.Dialects.Min = "2.0.2" })},
		{"smb dialect 3.2", "Dialects.Max", smb(func(s *SMB) { s.Dialects.Max = "3.2" })},
		{"smb dialects inverted", "Dialects.Max", smb(func(s *SMB) { s.Dialects.Min, s.Dialects.Max = "3.1.1", "3.0" })},
	} {
		err := c.s.Validate()
		if err == nil || !strings.Contains(err.Error(), "settings: "+c.field+": ") {
			t.Errorf("%s: Validate: %v, want an error naming %s", c.name, err, c.field)
		}
	}
}

// The impl id's strings are refused past 1024 bytes, not UTF-8 or holding a
// control character, and its date past the last nanosecond of a second, each
// naming its field and its rule (RFC 21 section 3.3).
func TestImplIDRefused(t *testing.T) {
	texts := []struct {
		name, value, rule string
	}{
		{"1025 bytes", strings.Repeat("a", 1025), "1025 bytes is above 1024"},
		{
			"1025 bytes in 1024 characters",
			strings.Repeat("a", 1023) + "\u00e9",
			"1025 bytes is above 1024",
		},
		{"not UTF-8", "a\xffb", "is not valid UTF-8"},
		{"NUL", "a\x00b", "holds a control character"},
		{"tab", "a\tb", "holds a control character"},
		{"line feed", "a\nb", "holds a control character"},
		{"DEL", "a\x7fb", "holds a control character"},
		{"NEL", "a\u0085b", "holds a control character"},
	}

	for _, c := range texts {
		for field, set := range map[string]func(*NFS){
			"ImplID.Domain": func(s *NFS) {
				s.ImplID.Domain = c.value
			},
			"ImplID.Name": func(s *NFS) {
				s.ImplID.Name = c.value
			},
		} {
			s := validNFS()
			set(&s)

			want := "settings: " + field + ": " + c.rule
			if err := s.Validate(); err == nil || err.Error() != want {
				t.Errorf("%s of %s: Validate: %v, want %q", field, c.name, err, want)
			}
		}
	}

	s := validNFS()
	s.ImplID.Date.NSeconds = 1_000_000_000

	want := "settings: ImplID.Date.NSeconds: 1000000000 is above 999999999"
	if err := s.Validate(); err == nil || err.Error() != want {
		t.Errorf("a date of 1000000000 nseconds: Validate: %v, want %q", err, want)
	}
}

// Every other value of the impl id is accepted: empty strings, 1024 bytes,
// any other UTF-8, and a date at either end of its range.
func TestImplIDAccepted(t *testing.T) {
	long := strings.Repeat("a", 1024)

	for _, id := range []ImplID{
		{},
		{Domain: long, Name: long},
		{Domain: "not a domain", Name: `Filer 9, admin@site \ "x" %s`},
		{Domain: "b\u00fccher.example", Name: "\u200e\u65e5\u672c\ufffd"},
		{Date: ImplDate{Seconds: math.MinInt64, NSeconds: 999_999_999}},
		{Date: ImplDate{Seconds: math.MaxInt64}},
	} {
		s := validNFS()
		s.ImplID = id

		if err := s.Validate(); err != nil {
			t.Errorf("ImplID %+v: Validate: %v, want accepted", id, err)
		}
	}
}

// A record of the impl id keeps the default of every member it omits, at
// both levels, and an empty string it names is empty, not the default (RFC 20
// section 3.6).
func TestImplIDDecodesOverItsDefaults(t *testing.T) {
	for record, want := range map[string]ImplID{
		`{}`:               {Domain: "dittofs.io", Name: "DittoFS"},
		`{"name":"Filer"}`: {Domain: "dittofs.io", Name: "Filer"},
		`{"domain":""}`:    {Name: "DittoFS"},
		`{"date":{"nseconds":5}}`: {
			Domain: "dittofs.io",
			Name:   "DittoFS",
			Date:   ImplDate{NSeconds: 5},
		},
	} {
		s := DefaultNFS()
		if err := decode(`{"impl_id":`+record+`}`, &s); err != nil {
			t.Fatalf("%s: %v", record, err)
		}

		if s.ImplID != want {
			t.Errorf("%s: ImplID is %+v, want %+v", record, s.ImplID, want)
		}
	}
}

// The two live TLS modes carry NFS over StartTLS, so each needs its
// certificate and key, named by the file that is missing; with both named the
// mode is accepted though the files point nowhere, since Validate shapes the
// setting and never reads a file: the adapter loads them at New and at a
// Reconfigure, refusing one it cannot load (RFC 20 sections 3.6 and 5.5).
func TestTLSModesNeedTheirCertFiles(t *testing.T) {
	for _, c := range []struct {
		name string
		tls  TLS
		want string
	}{
		{"require without a key", TLS{Mode: "require", CertFile: "cert.pem"}, "TLS.KeyFile"},
		{
			"opportunistic without a certificate",
			TLS{Mode: "opportunistic", KeyFile: "key.pem"},
			"TLS.CertFile",
		},
	} {
		s := validNFS()
		s.TLS = c.tls
		err := s.Validate()
		if err == nil || !strings.Contains(err.Error(), "settings: "+c.want+": ") {
			t.Errorf("%s: Validate: %v, want an error naming %s", c.name, err, c.want)
		}
	}
	for _, mode := range []string{"opportunistic", "require"} {
		s := validNFS()
		s.TLS = TLS{Mode: mode, CertFile: "no/such/dir/cert.pem", KeyFile: "no/such/dir/key.pem"}
		if err := s.Validate(); err != nil {
			t.Errorf("Mode %s with both files named: %v, want accepted, no file read here", mode, err)
		}
	}
	if err := validNFS().Validate(); err != nil {
		t.Errorf("Mode off with no file: %v, want accepted", err)
	}
}

// Every range of known versions in order is accepted, single-version ranges
// included.
func TestVersionRangesAccepted(t *testing.T) {
	for _, v := range []VersionRange{{"3", "3"}, {"4.0", "4.2"}, {"4.1", "4.1"}} {
		n := validNFS()
		n.Versions = v
		if err := n.Validate(); err != nil {
			t.Errorf("NFS %s..%s: %v, want accepted", v.Min, v.Max, err)
		}
	}
	s := validSMB()
	s.Dialects = VersionRange{Min: "3.0.2", Max: "3.0.2"}
	if err := s.Validate(); err != nil {
		t.Errorf("SMB 3.0.2..3.0.2: %v, want accepted", err)
	}
}

// decode decodes a record over dst as the loader does: over the defaults,
// refusing a key the shape does not name.
//
// ponytail: encoding/json stands in for the node's loader, which does not
// exist yet; once it does, these cases run through it instead.
func decode(record string, dst any) error {
	d := json.NewDecoder(strings.NewReader(record))
	d.DisallowUnknownFields()
	return d.Decode(dst)
}

// A record decoded over the defaults changes only what it names, down to one
// field of a nested range.
func TestDecodeOverDefaultsKeepsWhatTheRecordOmits(t *testing.T) {
	got := DefaultSMB()
	if err := decode(`{"dialects": {"max": "3.0"}}`, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := DefaultSMB()
	want.Dialects.Max = "3.0"
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decoded %+v, want %+v", got, want)
	}
}

// Addrs is the node's: no record carries it, under any key. A record naming
// addrs is refused as an unknown field, and settings holding addresses
// encode to a record that sets none.
func TestNoRecordCarriesAddrs(t *testing.T) {
	s := DefaultNFS()
	if err := decode(`{"addrs": ["127.0.0.1"]}`, &s); err == nil || !strings.Contains(err.Error(), `unknown field "addrs"`) {
		t.Errorf("decode of a record naming addrs: %v, want refused as an unknown field", err)
	}
	record, err := json.Marshal(validNFS())
	if err != nil {
		t.Fatal(err)
	}
	s = DefaultNFS()
	if err := decode(string(record), &s); err != nil || s.Addrs != nil {
		t.Errorf("decode of %s: Addrs = %v, err %v; want no addresses and no error", record, s.Addrs, err)
	}
}

// The drain timeout is at least the break deadline (35 s) plus the request
// deadline (30 s).
func TestDrainTimeoutFloor(t *testing.T) {
	s := validNFS()
	s.DrainTimeout = 64 * time.Second
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "DrainTimeout") {
		t.Errorf("DrainTimeout 64s: %v, want refused naming DrainTimeout", err)
	}
	s.DrainTimeout = 65 * time.Second
	if err := s.Validate(); err != nil {
		t.Errorf("DrainTimeout 65s: %v, want accepted", err)
	}
}
