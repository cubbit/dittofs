package vfstest_test

import (
	"strconv"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// A test at a high -count allocates enough users in one binary to reach the
// uid a store refuses as anonymous's, so the allocator must step over it
// without naming it or any other uid twice.
func TestUnclaimedUIDStepsOverTheAnonymousUID(t *testing.T) {
	const (
		allocations = 6000  // carries the walk past the anonymous uid
		anonymousID = 65534 // what validIDs in pkg/metadata/users.go refuses beside root's 0
	)
	var below, above bool
	seen := make(map[string]struct{}, allocations)
	for n := uint64(1); n <= allocations; n++ {
		uid := vfstest.UnclaimedUID(n)
		v, err := strconv.ParseUint(uid, 10, 32)
		if err != nil || strconv.FormatUint(v, 10) != uid {
			t.Fatalf("allocation %d named uid %q, want a canonical decimal uid", n, uid)
		}
		if v == 0 || v == anonymousID {
			t.Fatalf("allocation %d named uid %d, want neither root's nor anonymous's", n, v)
		}
		if _, dup := seen[uid]; dup {
			t.Fatalf("allocation %d named uid %d, already handed out", n, v)
		}
		seen[uid] = struct{}{}
		below = below || v < anonymousID
		above = above || v > anonymousID
	}
	if !below || !above {
		t.Fatalf("the walk named uids below %d: %v, above it: %v, want it to cross it", anonymousID, below, above)
	}
}
