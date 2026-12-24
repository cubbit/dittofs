package vfs

import "github.com/cubbit/dittofs/pkg/metadata/entity"

// NameRule is a share's name rule, which decides how an adapter spells its
// names.
type NameRule = entity.NameRule

const (
	NamesPOSIX   = entity.NamesPOSIX
	NamesWindows = entity.NamesWindows
)

// SpellReserved is name with each character Windows reserves replaced by its
// private-use code point, as a share of the windows rule stores it.
func SpellReserved(name []byte) []byte { return entity.SpellReserved(name) }

// UnspellReserved is name, valid UTF-8, with each code point SpellReserved
// writes replaced by its character.
func UnspellReserved(name []byte) []byte { return entity.UnspellReserved(name) }

// ReservedDevice reports a name Windows opens a device by.
func ReservedDevice(name []byte) bool { return entity.ReservedDevice(name) }
