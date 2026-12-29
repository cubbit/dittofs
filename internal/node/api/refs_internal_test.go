package api

import (
	"bytes"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

const (
	uuidA = "0b5c1a7e-2f4d-4c8e-9a1b-3c5d7e9f1a2b"
	uuidB = "f1c2d3e4-0516-4728-b93a-4b5c6d7e8f90"
)

func rawUUID(t *testing.T, s string) [16]byte {
	t.Helper()
	id, err := entity.ParseShareID(s)
	if err != nil {
		t.Fatal(err)
	}

	return id
}

// targetFilter is the resource the audit's target filter reads text as.
func targetFilter(text string) (entity.ResourceRef, error) {
	f, err := auditFilter(map[string]string{"target": text})
	if err != nil {
		return entity.ResourceRef{}, err
	}

	return *f.Target, nil
}

func targetText(ref entity.ResourceRef) string {
	r := refOf(ref)

	return r.Kind + ":" + r.ID
}

// Each kind's ID reads in the kind's own form, and the filter takes that
// text back to the same bytes, whatever its length or its characters.
func TestRefText(t *testing.T) {
	a, b := rawUUID(t, uuidA), rawUUID(t, uuidB)
	pair := slices.Concat(a[:], b[:])
	setting := func(k entity.ScopeKind, key string) []byte {
		scope := entity.SettingScope{Kind: k}
		if k != entity.ScopeInstallation {
			scope.ID = a
		}

		return entity.SettingRef(scope, key).ID
	}

	for _, tc := range []struct {
		name string
		kind entity.ResourceKind
		id   []byte
		want string
	}{
		{"share", entity.ResourceShare, a[:], "share:" + uuidA},
		{"no ID", entity.ResourceShare, nil, "share:"},
		{"no adapter", entity.ResourceAdapter, nil, "adapter:"},
		{"no grant", entity.ResourceGrant, nil, "grant:"},
		{"no setting", entity.ResourceSetting, nil, "setting:"},
		{"grant", entity.ResourceGrant, pair, "grant:" + uuidA + "/" + uuidB},
		{"membership", entity.ResourceMembership, pair, "membership:" + uuidA + "/" + uuidB},
		{"principal's quota", entity.ResourceQuota, pair, "quota:" + uuidA + "/" + uuidB},
		{"default quota", entity.ResourceQuota, a[:], "quota:" + uuidA},
		{"adapter nfs", entity.ResourceAdapter, []byte("nfs"), "adapter:nfs"},
		{"adapter smb", entity.ResourceAdapter, []byte("smb"), "adapter:smb"},

		{"netgroup of 16 bytes", entity.ResourceNetgroup, []byte("render-farm-0001"), "netgroup:render-farm-0001"},
		{"netgroup spelled as hex", entity.ResourceNetgroup, []byte("0x6162"), "netgroup:0x6162"},
		{"netgroup spelled as a UUID", entity.ResourceNetgroup, []byte(uuidA), "netgroup:" + uuidA},
		{"netgroup with separators", entity.ResourceNetgroup, []byte("a/b:c%d"), "netgroup:a/b:c%25d"},
		{"netgroup with an accent", entity.ResourceNetgroup, []byte("é +1"), "netgroup:é +1"},
		{"netgroup of invalid UTF-8", entity.ResourceNetgroup, []byte("a\xffb"), "netgroup:a%FFb"},
		{"netgroup with a direction mark", entity.ResourceNetgroup, []byte("a\u202eb"), "netgroup:a%E2%80%AEb"},
		{"netgroup with spaces", entity.ResourceNetgroup, []byte(" a  b   c d "), "netgroup:%20a %20b %20%20c d%20"},
		{"netgroup of a space", entity.ResourceNetgroup, []byte(" "), "netgroup:%20"},

		{"installation setting of 16 bytes", entity.ResourceSetting, setting(entity.ScopeInstallation, "log.level.audit"), "setting:installation/log.level.audit"},
		{"node setting", entity.ResourceSetting, setting(entity.ScopeNode, "a/b"), "setting:node/" + uuidA + "/a/b"},
		{"namespace setting", entity.ResourceSetting, setting(entity.ScopeNamespace, "a/b"), "setting:namespace/" + uuidA + "/a/b"},
		{"store setting", entity.ResourceSetting, setting(entity.ScopeRemote, "a/b"), "setting:store/" + uuidA + "/a/b"},
		{"share setting", entity.ResourceSetting, setting(entity.ScopeShare, "a/b"), "setting:share/" + uuidA + "/a/b"},
		{"setting with control characters", entity.ResourceSetting, setting(entity.ScopeInstallation, "a\x1b[31m\n"), "setting:installation/a%1B[31m%0A"},
		{"setting with spaces", entity.ResourceSetting, setting(entity.ScopeInstallation, " a  b   c d "), "setting:installation/%20a %20b %20%20c d%20"},
		{"store setting to escape", entity.ResourceSetting, setting(entity.ScopeRemote, "a\x1b  b"), "setting:store/" + uuidA + "/a%1B %20b"},
		{"share setting to escape", entity.ResourceSetting, setting(entity.ScopeShare, "a\x1b  b"), "setting:share/" + uuidA + "/a%1B %20b"},

		{"grant listing", entity.ResourceGrant, a[:], "grant:" + uuidA},
		{"setting that is a bare UUID", entity.ResourceSetting, a[:], "setting:" + uuidA},
		{"setting with no key", entity.ResourceSetting, setting(entity.ScopeInstallation, ""), "setting:0x01"},
		{
			"setting of an unknown scope", entity.ResourceSetting,
			slices.Concat([]byte{9}, a[:], []byte("key")),
			"setting:0x090b5c1a7e2f4d4c8e9a1b3c5d7e9f1a2b6b6579",
		},
		{"setting whose key is no UTF-8", entity.ResourceSetting, []byte{1, 0xff}, "setting:0x01ff"},
		{"adapter no node serves", entity.ResourceAdapter, []byte("foo"), "adapter:0x666f6f"},
		{"share of another length", entity.ResourceShare, []byte("abc"), "share:0x616263"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := entity.ResourceRef{Kind: tc.kind, ID: tc.id}
			if got := targetText(ref); got != tc.want {
				t.Errorf("%v %q reads as %q, want %q", tc.kind, tc.id, got, tc.want)
			}

			got, err := targetFilter(tc.want)
			if err != nil || got.Kind != tc.kind || !bytes.Equal(got.ID, tc.id) {
				t.Errorf(
					"filter %q names %v %q (%v), want %v %q",
					tc.want,
					got.Kind,
					got.ID,
					err,
					tc.kind,
					tc.id,
				)
			}
		})
	}
}

// Text the audit never prints names nothing: the filter refuses it, stating
// the form of the kind it names and none of the text.
func TestTargetFilterRefused(t *testing.T) {
	a, b := rawUUID(t, uuidA), rawUUID(t, uuidB)
	key := entity.SettingRef(entity.SettingScope{Kind: entity.ScopeInstallation}, "log.level").ID

	const (
		noKind   = "not kind:id"
		share    = "not share:<ID>, the ID a UUID in lower case"
		grant    = "not grant:<share ID> or grant:<share ID>/<principal ID>, each ID a UUID in lower case"
		member   = "not membership:<group ID>/<member ID>, each ID a UUID in lower case"
		quota    = "not quota:<share ID> or quota:<share ID>/<principal ID>, each ID a UUID in lower case"
		adapter  = "not adapter:nfs or adapter:smb"
		netgroup = "not netgroup:<name>, the name as the audit prints it"
		setting  = "not setting:installation/<key> or setting:<scope>/<ID>/<key>, the scope node, namespace, " +
			"store or share, the ID a UUID in lower case, the key as the audit prints it"
	)

	for _, tc := range []struct {
		name, text, want string
	}{
		{"no colon", "share", noKind},
		{"unknown kind", "nope:x", noKind},
		{"no kind", ":" + uuidA, noKind},
		{"upper case UUID", "share:" + strings.ToUpper(uuidA), share},
		{"text for a UUID", "share:projects", share},
		{"hex of a UUID", "share:0x" + strings.ReplaceAll(uuidA, "-", ""), share},
		{"upper case hex", "share:0xAB", share},
		{"empty hex", "share:0x", share},
		{"a pair for a share", "share:" + uuidA + "/" + uuidB, share},
		{"old base64 of a grant", "grant:" + base64.RawURLEncoding.EncodeToString(slices.Concat(a[:], b[:])), grant},
		{"one UUID too many", "grant:" + uuidA + "/" + uuidB + "/" + uuidA, grant},
		{"half a grant", "grant:" + uuidA + "/", grant},
		{"upper case member", "membership:" + uuidA + "/" + strings.ToUpper(uuidB), member},
		{"half a quota", "quota:/" + uuidB, quota},
		{"adapter no node serves", "adapter:foo", adapter},
		{"old base64 of an adapter", "adapter:bmZz", adapter},
		{"hex of an adapter's name", "adapter:0x6e6673", adapter},
		{"lower case escape", "netgroup:a%2fb%ff", netgroup},
		{"escape of a plain letter", "netgroup:%41", netgroup},
		{"cut escape", "netgroup:a%2", netgroup},
		{"raw leading space", "netgroup: a", netgroup},
		{"raw trailing space", "netgroup:a ", netgroup},
		{"raw repeated space", "netgroup:a  b", netgroup},
		{"escaped inner space", "netgroup:a%20b", netgroup},
		{"old base64 of a setting", "setting:" + base64.RawURLEncoding.EncodeToString(key), setting},
		{"setting with no scope", "setting:log.level", setting},
		{"setting with no key", "setting:installation/", setting},
		{"unknown scope", "setting:cluster/" + uuidA + "/k", setting},
		{"the stored word of a store's scope", "setting:remote/" + uuidA + "/k", setting},
		{"scope with no ID", "setting:share/k", setting},
		{"scope with no key", "setting:share/" + uuidA + "/", setting},
		{"raw leading space in a key", "setting:installation/ a", setting},
		{"raw trailing space in a key", "setting:installation/a ", setting},
		{"raw repeated space in a key", "setting:installation/a  b", setting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := targetFilter(tc.text)

			var fe *fieldError
			if !errors.As(err, &fe) {
				t.Fatalf(
					"filter %q names %v %q (%v), want it refused",
					tc.text,
					ref.Kind,
					ref.ID,
					err,
				)
			}

			if fe.field != "target" || fe.detail != tc.want {
				t.Errorf(
					"filter %q refused on %s, %q, want on target, %q",
					tc.text,
					fe.field,
					fe.detail,
					tc.want,
				)
			}
		})
	}
}

// Any ID of any kind reads as text of one line whose end and columns show,
// which names that ID back, and any text the filter takes is the text of the
// ID it names.
func FuzzTarget(f *testing.F) {
	f.Add(uint8(entity.ResourceNetgroup), []byte("a  b%\xff"), "a%20")
	f.Add(uint8(entity.ResourceSetting), []byte("\x01log.level.audit"), "store/"+uuidA+"/k")
	f.Add(uint8(entity.ResourceSetting), []byte("\x05"+uuidA), "share/"+uuidA+"/a/b")
	f.Add(uint8(entity.ResourceGrant), []byte(uuidA[:32]), uuidA+"/"+uuidB)
	f.Add(uint8(entity.ResourceShare), []byte("abc"), "0x616263")
	f.Add(uint8(entity.ResourceGrant), []byte{}, "")
	f.Fuzz(func(t *testing.T, k uint8, id []byte, text string) {
		kind := entity.ResourceKind(k)
		if kind.String() == "" {
			return
		}

		s := targetText(entity.ResourceRef{Kind: kind, ID: id})
		hidden := strings.ContainsFunc(s, func(r rune) bool {
			return !unicode.IsPrint(r)
		})

		if hidden || strings.Contains(s, "  ") || strings.HasSuffix(s, " ") {
			t.Errorf("%v %q reads as %q, want printing characters and no hidden space", kind, id, s)
		}

		if got, err := targetFilter(s); err != nil || got.Kind != kind || !bytes.Equal(got.ID, id) {
			t.Errorf("filter %q names %v %q (%v), want %v %q", s, got.Kind, got.ID, err, kind, id)
		}

		named, err := targetFilter(kind.String() + ":" + text)
		if err != nil {
			return
		}

		if got := targetText(named); got != kind.String()+":"+text {
			t.Errorf("filter %q names %q, which reads as %q", text, named.ID, got)
		}
	})
}
