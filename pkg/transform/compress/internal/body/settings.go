package body

import (
	"fmt"
	"math"
)

// The levels a configuration may name, which only zstd takes (RFC 5
// Appendix A): what one signed byte holds, up to the top of zstd's own scale.
const (
	minLevel = -128
	maxLevel = 22
)

// Settings parses a compressor's settings strictly: with_encryption, whose
// only value is the string "accept" (RFC 5 §3.2), and, when withLevel, level,
// an integer from minLevel to maxLevel, given as an int, an int64 or an
// integral float64, the form encoding/json decodes a number to. Any other
// key or value fails, so a misspelt key fails the chain's build rather than
// writing under a chain ID the operator did not mean. It returns the level
// and whether one was given.
//
// with_encryption is the consent the chain reads to compress beside
// encryption (RFC 5 Appendix A, "Leaks"): with it, a body's size depends on
// its content even under encryption, and nothing about that content is
// hidden from whoever sees the stored sizes. It changes no body, so it is no
// part of a compressor's LengthKey.
func Settings(s map[string]any, withLevel bool) (level int, given bool, err error) {
	for k, v := range s {
		switch {
		case k == "with_encryption":
			if v != "accept" {
				return 0, false, fmt.Errorf("with_encryption is %#v, and its one value is \"accept\"", v)
			}
		case k == "level" && withLevel:
			if level, err = levelOf(v); err != nil {
				return 0, false, err
			}
			given = true
		default:
			return 0, false, fmt.Errorf("unknown setting %q", k)
		}
	}

	return level, given, nil
}

// levelOf is v as a level, range-checked before any conversion.
func levelOf(v any) (int, error) {
	var f float64

	switch x := v.(type) {
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	case float64:
		f = x
	default:
		return 0, fmt.Errorf("level is %#v, not a number", v)
	}

	if f != math.Trunc(f) || f < minLevel || f > maxLevel {
		return 0, fmt.Errorf("level is %v, not an integer from %d to %d", v, minLevel, maxLevel)
	}

	return int(f), nil
}
