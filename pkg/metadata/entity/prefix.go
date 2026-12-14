package entity

import "strings"

// PrefixesOverlap reports whether one prefix is the other or begins with
// it, compared as bytes, as S3 compares keys: case and Unicode form count.
// Every prefix is non-empty and ends in "/", which the prefix's own check
// holds, so no prefix names the whole bucket and a byte prefix is a whole
// path segment's: ns/ does not overlap ns2/. The content wiring calls it
// before the create's check has judged the prefix, on one ending in "/" only.
func PrefixesOverlap(a, b string) bool {
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}
