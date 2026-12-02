package translate

import "math"

// Room is a total and what is left of it: the limit and max(0, limit -
// usage), or 2^63 - 1 and that less usage where the limit is 0, none. Usage
// above a lowered limit leaves 0, never a wrapped count. NFSv3's FSSTAT and
// NFSv4's space, files and quota attributes report it, so df reads the same
// over both versions.
func Room(limit, usage int64) (total, free uint64) {
	if limit <= 0 {
		limit = math.MaxInt64
	}
	return uint64(limit), uint64(max(limit-max(usage, 0), 0))
}
