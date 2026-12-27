package entity

import (
	"encoding/binary"
	"strings"
	"sync"
	"unicode/utf8"

	"lukechampine.com/blake3"
)

//go:generate go run ./internal/upcasegen
//go:generate go run ./internal/principalfoldgen

// FoldRule is how a share's entry keys are folded, by the ID the store's
// format record names it by. A share's rule is bound when it is created and
// never changes, so no key is ever re-folded.
type FoldRule uint32

const (
	// FoldIdentity keys a name by its bytes: case-sensitive shares.
	FoldIdentity FoldRule = 1
	// FoldUpcase maps each UTF-16 code unit of a name through one frozen
	// 16-bit upcase table, unit for unit, with no normalisation: how NTFS
	// compares names. The table folds exactly what the Windows table folds,
	// so no two names Windows keeps apart become one entry. It is not Unicode
	// case folding: a letter outside the BMP is compared as given; ß, the
	// capital sharp s and the Kelvin, Ohm and Angstrom signs upcase to
	// themselves; and so do dotless ı, long ſ, final ς, the micro sign and
	// the titlecase digraphs such as ǅ.
	FoldUpcase FoldRule = 2
)

var foldRules = []string{FoldIdentity: "identity", FoldUpcase: "upcase"}

func (r FoldRule) String() string {
	if int(r) < len(foldRules) {
		return foldRules[r]
	}
	return ""
}

// FoldRules is every rule this binary implements.
var FoldRules = []FoldRule{FoldIdentity, FoldUpcase}

var upcase = func() *[1 << 16]uint16 {
	var t [1 << 16]uint16
	for i := range t {
		t[i] = uint16(i)
	}
	for i := 0; i < len(upcasePairs); i += 2 {
		t[upcasePairs[i]] = upcasePairs[i+1]
	}
	return &t
}()

// Fold is name's key under rule: two names are the same under it exactly when
// their folds are equal. A name that is not valid UTF-8, which has no UTF-16
// code units and which ValidateName refuses on a share folded by FoldUpcase,
// folds to itself, whole, so it matches only its own bytes.
func (r FoldRule) Fold(name []byte) []byte {
	if r != FoldUpcase || !utf8.Valid(name) {
		return name
	}
	out := make([]byte, 0, len(name))
	for len(name) > 0 {
		c, n := utf8.DecodeRune(name)
		if c <= 0xFFFF {
			c = rune(upcase[c])
		}
		out = utf8.AppendRune(out, c)
		name = name[n:]
	}
	return out
}

// FoldShareName is the form share names are unique under: the upcase rule,
// as SMB servers compare them.
func FoldShareName(name string) string { return string(FoldUpcase.Fold([]byte(name))) }

// FoldPrincipalName is the form user and group names are unique under:
// simple Unicode case folding, each rune replaced by the smallest rune of its
// case-folding orbit, so two names strings.EqualFold calls equal share one
// key and the Kelvin sign folds with k. Bytes that are not valid UTF-8 are
// kept as they are.
//
// decision: the fold reads only principalFold, frozen from Unicode 15, never
// the toolchain's unicode tables, because every user and group name row is
// keyed by it. A pair a newer Unicode adds to an orbit is deliberately not
// folded: those names stay distinct keys. Regenerate the table under a newer
// version only together with a migration that re-keys every name row.
func FoldPrincipalName(name string) string {
	out := make([]byte, 0, len(name))
	for len(name) > 0 {
		c, n := utf8.DecodeRuneInString(name)
		if c == utf8.RuneError && n <= 1 {
			out = append(out, name[0])
		} else if f, ok := principalFold[c]; ok {
			out = utf8.AppendRune(out, f)
		} else {
			out = utf8.AppendRune(out, c)
		}
		name = name[n:]
	}
	return string(out)
}

// PrincipalUserPart is the user part of a name as presented, without a
// DOMAIN\ prefix or an @realm suffix, folded as FoldPrincipalName folds it,
// so every spelling of one account gives one key.
func PrincipalUserPart(name string) string {
	if _, user, ok := strings.Cut(name, `\`); ok {
		name = user
	}
	if i := strings.LastIndexByte(name, '@'); i >= 0 {
		name = name[:i]
	}
	return FoldPrincipalName(name)
}

// DigestKeyLen is the length of a share's digest key.
const DigestKeyLen = 32

// fileIDContext begins the input of a share's file ID digest. No name holds a
// slash, so no entry's digest is taken over the same input.
const fileIDContext = "/file-id/"

// FileIDHigh is the high half of the 128-bit ID a protocol reports for each
// of s's files, whose low half is the file's Number: the first 8 bytes of
// keyed BLAKE3 over fileIDContext and s's ID, read big-endian, under s's
// digest key. It never changes, and reveals neither the ID nor the key.
//
// ponytail: builds a hasher on each call. Keep the digest with the share as
// admission caches it when StatFS shows in a profile.
func (s Share) FileIDHigh() uint64 {
	h := blake3.New(digestBytes, s.DigestKey[:])
	_, _ = h.Write(append([]byte(fileIDContext), s.ID[:]...)) // a hash never fails a write
	return binary.BigEndian.Uint64(h.Sum(nil))
}

// digestBytes is the length of a digest, the shortest blake3 output.
const digestBytes = 8

// Digester orders a share's directory entries and is the listing cookie after
// one: a 63-bit keyed hash of an entry's folded key, under the share's digest
// key. A digest is never 0, 1 or 2, the cookies NFS reserves, and its top bit
// is clear. The key is drawn at random when the share is created, so no
// client can choose names that collide.
//
// A Digester keeps its hashers for reuse and is safe for concurrent use. Its
// key never changes, so it must outlive every name digested under it.
type Digester struct {
	key  [DigestKeyLen]byte
	pool sync.Pool // of *digestHasher, keyed and reset before reuse
}

// digestHasher is a reusable keyed hasher with the buffer its sum is written
// into, so neither the hasher nor the sum is allocated per digest.
type digestHasher struct {
	h   *blake3.Hasher
	sum [digestBytes]byte
}

// NewDigester returns a Digester hashing under key.
func NewDigester(key [DigestKeyLen]byte) *Digester {
	d := &Digester{key: key}
	d.pool.New = func() any { return &digestHasher{h: blake3.New(digestBytes, d.key[:])} }
	return d
}

// Digest is the digest of folded.
func (d *Digester) Digest(folded []byte) uint64 {
	dh := d.pool.Get().(*digestHasher)
	dh.h.Reset()              // clears the input, keeping the key
	_, _ = dh.h.Write(folded) // a hash never fails a write
	dh.h.Sum(dh.sum[:0])
	digest := binary.BigEndian.Uint64(dh.sum[:])
	d.pool.Put(dh)
	return max(digest>>1, 3)
}
