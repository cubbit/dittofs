package translate

import (
	"bytes"
	"unicode/utf8"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// NameToSMB is the name SMB shows for stored, an entry's or a stream's, on a
// share of rule, and "" and false for a name it hides: one that is not valid UTF-8,
// one no share stores, and one NameFromSMB would not take back to the same
// bytes, as on a posix share a name already holding a code point that spells
// a reserved character (RFC 22 section 12.3).
//
// decision: this and NameFromSMB are the one mapping of names, for a path, a
// listing, a reparse buffer and a notification alike, so a name is spelled
// one way everywhere. On a windows share neither maps, since the share itself
// stores a reserved character in its private-use spelling (RFC 7 section
// 3.8); a second mapping would show two names as one. Overturned if a share
// is given a character set of its own.
func NameToSMB(stored []byte, rule vfs.NameRule) (string, bool) {
	if !utf8.Valid(stored) || unstorable(stored) {
		return "", false
	}
	if rule == vfs.NamesWindows {
		if holdsReserved(stored) {
			return "", false
		}
		return string(stored), true
	}
	if !bytes.Equal(vfs.UnspellReserved(stored), stored) {
		return "", false
	}
	return string(vfs.SpellReserved(stored)), true
}

// NameFromSMB is the stored name that name, the base or the stream name of a
// path's component, already split at the wire's colons, stands for on a share
// of rule whose names are at most maxBytes long as stored. The name is as the
// codec decodes it, so an unpaired surrogate is not valid UTF-8 and is refused
// here with a reserved character, and with a name that converts to "." or
// "..": ErrInvalid with cause BadName, and ErrNameTooLong past the bound.
//
// decision: a space or a dot that ends the name is not refused, though a
// Windows client cannot open such a name: a posix share stores it, and a
// windows share's own rule refuses it. Nor is a device's name, so that a file
// NFS made under one opens; NewNameFromSMB refuses it.
func NameFromSMB(name string, rule vfs.NameRule, maxBytes int) ([]byte, error) {
	stored := []byte(name)
	if !utf8.Valid(stored) || holdsReserved(stored) {
		return nil, &vfs.InvalidError{Cause: vfs.BadName}
	}
	if rule != vfs.NamesWindows {
		stored = vfs.UnspellReserved(stored)
	}
	if unstorable(stored) {
		return nil, &vfs.InvalidError{Cause: vfs.BadName}
	}
	if len(stored) > maxBytes {
		return nil, vfs.ErrNameTooLong
	}
	return stored, nil
}

// NewNameFromSMB is NameFromSMB for the base name a create, a rename or a
// link gives a file, which may be no device's: the client that made it could
// not open it. A stream may be named as a device is, so its name takes
// NameFromSMB. The name is judged as sent, so one spelling the dot of "CON."
// in private use is no device's.
func NewNameFromSMB(name string, rule vfs.NameRule, maxBytes int) ([]byte, error) {
	if vfs.ReservedDevice([]byte(name)) {
		return nil, &vfs.InvalidError{Cause: vfs.BadName}
	}
	return NameFromSMB(name, rule, maxBytes)
}

// unstorable reports a name no share stores: the empty one, "." and "..", and
// one holding a slash or a NUL.
func unstorable(name []byte) bool {
	return len(name) == 0 || string(name) == "." || string(name) == ".." || bytes.ContainsAny(name, "/\x00")
}

// holdsReserved reports a name holding a character Windows allows nowhere in
// a name but the slash and the NUL, which unstorable reports. The spaces and
// dots at its end are allowed, so they are cut before the name is spelled.
func holdsReserved(name []byte) bool {
	body := bytes.TrimRight(name, " .")
	return !bytes.Equal(vfs.SpellReserved(body), body)
}
