package api

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

const (
	uuidLen = len(entity.ShareID{}) // every ID that is a UUID
	pairLen = 2 * uuidLen           // pairRef's two IDs

	// storeScopeWord is what the API's paths and dfsctl call a store's scope,
	// which entity.ScopeRemote names otherwise.
	storeScopeWord = "store"
	hexPrefix      = "0x"
)

// refOf is ref on the wire: its kind's name and its ID as refText spells it.
func refOf(ref entity.ResourceRef) apiv1.Ref {
	return apiv1.Ref{Kind: ref.Kind.String(), ID: refText(ref)}
}

// refText is ref's ID in its kind's own form: two UUIDs for a pair, the name
// for an adapter or a netgroup, the scope and the key for a setting, and a
// UUID for every other kind. An ID that is not in its kind's form, such as
// the share's alone that a refused listing of grants records, reads as a UUID
// when it has a UUID's length and as hex otherwise. A netgroup's never does,
// since both spell a name a netgroup may have. No ID reads as no text.
func refText(ref entity.ResourceRef) string {
	id := ref.ID

	switch ref.Kind {
	case entity.ResourceNetgroup:
		return escapeText(string(id))
	case entity.ResourceAdapter:
		if slices.Contains(protocols, string(id)) {
			return string(id)
		}
	case entity.ResourceSetting:
		if s, ok := settingText(ref); ok {
			return s
		}
	case entity.ResourceGrant, entity.ResourceQuota, entity.ResourceMembership:
		if len(id) == pairLen {
			return idString([16]byte(id[:uuidLen])) + "/" + idString([16]byte(id[uuidLen:]))
		}
	}

	switch len(id) {
	case 0:
		return ""
	case uuidLen:
		return idString([16]byte(id))
	}

	return hexPrefix + hex.EncodeToString(id)
}

// settingText is a setting's scope, its scope's ID below installation, then
// its key, last since it may hold a slash; false for an ID that names no
// known scope or no key a route takes.
func settingText(ref entity.ResourceRef) (string, bool) {
	scope, key, ok := settingRefAt(ref)
	if !ok || scope.Kind.String() == "" || key == "" || !utf8.ValidString(key) {
		return "", false
	}

	switch scope.Kind {
	case entity.ScopeInstallation:
		return scope.Kind.String() + "/" + escapeText(key), true
	case entity.ScopeRemote:
		return storeScopeWord + "/" + idString(scope.ID) + "/" + escapeText(key), true
	}

	return scope.Kind.String() + "/" + idString(scope.ID) + "/" + escapeText(key), true
}

// escapeText is s with a percent sign, invalid UTF-8 and every character that
// does not print written %XX, byte by byte, so a refused request's name can
// carry no control code to a terminal. So is a space that is first, last or
// after another space: a table with no borders would show it as the end of
// its column, or as padding.
func escapeText(s string) string {
	var b strings.Builder

	for i, n := 0, 0; i < len(s); i += n {
		var r rune

		r, n = utf8.DecodeRuneInString(s[i:])
		hidden := r == ' ' && (i == 0 || i == len(s)-1 || s[i-1] == ' ')

		if r == '%' || r == utf8.RuneError && n == 1 || !unicode.IsPrint(r) || hidden {
			for _, c := range []byte(s[i : i+n]) {
				fmt.Fprintf(&b, "%%%02X", c)
			}
		} else {
			b.WriteString(s[i : i+n])
		}
	}

	return b.String()
}

// parseRef is the resource whose kind and ID read as s, "kind:id", refusing
// any other text, naming the form of its kind. Only the text refText prints
// for an ID names it, so one resource has one spelling.
func parseRef(s string) (entity.ResourceRef, error) {
	kind, text, ok := strings.Cut(s, ":")

	var k entity.ResourceKind
	if !ok || k.UnmarshalText([]byte(kind)) != nil {
		return entity.ResourceRef{}, &fieldError{field: "target", detail: "not kind:id"}
	}

	if text == "" {
		return entity.ResourceRef{Kind: k}, nil
	}

	ids := [][]byte{parseOwnForm(k, text)}
	if id, err := entity.ParseShareID(text); err == nil {
		ids = append(ids, id[:])
	}

	if digits, ok := strings.CutPrefix(text, hexPrefix); ok {
		if id, err := hex.DecodeString(digits); err == nil {
			ids = append(ids, id)
		}
	}

	for _, id := range ids {
		if ref := (entity.ResourceRef{Kind: k, ID: id}); refText(ref) == text {
			return ref, nil
		}
	}

	return entity.ResourceRef{}, &fieldError{field: "target", detail: "not " + refForm(k)}
}

// parseOwnForm is the ID s would spell in kind's own form, and any bytes or
// none when s is not in it: parseRef keeps only an ID that reads as s.
func parseOwnForm(kind entity.ResourceKind, s string) []byte {
	switch kind {
	case entity.ResourceAdapter:
		return []byte(s)
	case entity.ResourceNetgroup:
		name, _ := url.PathUnescape(s)
		return []byte(name)
	case entity.ResourceSetting:
		return parseSetting(s)
	case entity.ResourceGrant, entity.ResourceQuota, entity.ResourceMembership:
		first, second, _ := strings.Cut(s, "/")
		a, _ := entity.ParseShareID(first)
		b, _ := entity.ParseShareID(second)

		return slices.Concat(a[:], b[:])
	}

	return nil
}

// parseSetting is parseOwnForm for a setting.
func parseSetting(s string) []byte {
	word, key, _ := strings.Cut(s, "/")

	var scope entity.SettingScope
	if word == storeScopeWord {
		scope.Kind = entity.ScopeRemote
	} else if scope.Kind.UnmarshalText([]byte(word)) != nil {
		return nil
	}

	if scope.Kind != entity.ScopeInstallation {
		var id string

		id, key, _ = strings.Cut(key, "/")
		sid, _ := entity.ParseShareID(id)
		scope.ID = sid
	}

	key, _ = url.PathUnescape(key)

	return entity.SettingRef(scope, key).ID
}

// refForm is the form of a target of kind, for a refusal.
func refForm(kind entity.ResourceKind) string {
	k := kind.String() + ":"

	switch kind {
	case entity.ResourceAdapter:
		return k + strings.Join(protocols, " or "+k)
	case entity.ResourceNetgroup:
		return k + "<name>, the name as the audit prints it"
	case entity.ResourceSetting:
		return k + "installation/<key> or " + k + "<scope>/<ID>/<key>, " +
			"the scope node, namespace, store or share, " +
			"the ID a UUID in lower case, the key as the audit prints it"
	case entity.ResourceMembership:
		return k + "<group ID>/<member ID>, each ID a UUID in lower case"
	case entity.ResourceGrant, entity.ResourceQuota:
		return k + "<share ID> or " + k + "<share ID>/<principal ID>, each ID a UUID in lower case"
	}

	return k + "<ID>, the ID a UUID in lower case"
}
