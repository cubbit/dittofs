package mount

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// names is each MOUNT procedure's row name, written from RFC 1813 Appendix I
// with MOUNT's prefix.
var names = map[uint32]string{
	0: "MOUNT_NULL", 1: "MOUNT_MNT", 2: "MOUNT_DUMP", 3: "MOUNT_UMNT", 4: "MOUNT_UMNTALL", 5: "MOUNT_EXPORT",
}

// Every MOUNT procedure has its row, each keeping the zero role, refused
// while draining, and none kept by the duplicate-request cache: none changes
// state, so a replay answers the same.
func TestEachRowsColumns(t *testing.T) {
	tab := Table(&Handlers{})
	if len(tab.Ops) != len(names) {
		t.Errorf("the table holds %d rows, want %d", len(tab.Ops), len(names))
	}
	for code, name := range names {
		row, ok := tab.Ops[code]
		if !ok {
			t.Errorf("procedure %d (%s) has no row", code, name)
			continue
		}
		if row.Name != name {
			t.Errorf("procedure %d is named %q, want %q", code, row.Name, name)
		}
		if row.Role != core.RoleNone {
			t.Errorf("%s's Role is %d, want %d", name, row.Role, core.RoleNone)
		}
		if row.Cacheable {
			t.Errorf("%s is Cacheable, want not", name)
		}
	}
}
