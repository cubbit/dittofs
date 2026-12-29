package translate

import (
	"errors"
	"math"
	"strings"
	"unicode/utf16"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// MaxTarget is the longest target of a symbolic link SMB can show, in UTF-16
// code units: a reparse point's data has a 16-bit length, 12 bytes of which are
// fixed, and holds the target twice, at two bytes a unit (MS-FSCC 2.1.2.4). No
// store bounds a target, so one may be longer.
const MaxTarget = (math.MaxUint16 - 12) / (2 * 2)

// unitBytes is the most bytes of UTF-8 one UTF-16 code unit takes: a surrogate
// pair, two units, takes four.
const unitBytes = 3

// ErrTarget is a symbolic link whose target SMB cannot show: a component of
// it is a name SMB hides, or it is longer than MaxTarget.
var ErrTarget = errors.New("translate: a symbolic link's target that SMB cannot show")

// TargetToSMB is the path SMB shows for stored, a symbolic link's target, on a
// share of rule: each slash a backslash and each component spelled as NameToSMB
// spells it, "." and ".." as they are. relative says that it starts at the
// link's directory, not at a root. A target with a component NameToSMB hides is
// ErrTarget, never shown altered.
func TargetToSMB(stored []byte, rule vfs.NameRule) (shown string, relative bool, err error) {
	if len(stored) > unitBytes*MaxTarget { // longer than MaxTarget however it is spelled
		return "", false, ErrTarget
	}
	parts := strings.Split(string(stored), "/")
	for i, p := range parts {
		if p == "" || p == "." || p == ".." {
			continue
		}
		name, ok := NameToSMB([]byte(p), rule)
		if !ok {
			return "", false, ErrTarget
		}
		parts[i] = name
	}
	shown = strings.Join(parts, `\`)
	units := 0
	for _, r := range shown {
		units += utf16.RuneLen(r)
	}
	if units > MaxTarget {
		return "", false, ErrTarget
	}
	return shown, !strings.HasPrefix(string(stored), "/"), nil
}
