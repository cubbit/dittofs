package v3

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// columns is each NFSv3 procedure's name and its two columns, written from RFC
// 1813 section 3.3 and RFC 21 section 11.5: COMMIT flushes and GETATTR is
// context, so both run while draining, every other procedure keeps the zero
// role; the non-idempotent procedures are kept by the duplicate-request cache.
var columns = map[uint32]struct {
	name      string
	role      core.Role
	cacheable bool
}{
	0:  {"NULL", core.RoleNone, false},
	1:  {"GETATTR", core.RoleContext, false},
	2:  {"SETATTR", core.RoleNone, true},
	3:  {"LOOKUP", core.RoleNone, false},
	4:  {"ACCESS", core.RoleNone, false},
	5:  {"READLINK", core.RoleNone, false},
	6:  {"READ", core.RoleNone, false},
	7:  {"WRITE", core.RoleNone, true},
	8:  {"CREATE", core.RoleNone, true},
	9:  {"MKDIR", core.RoleNone, true},
	10: {"SYMLINK", core.RoleNone, true},
	11: {"MKNOD", core.RoleNone, true},
	12: {"REMOVE", core.RoleNone, true},
	13: {"RMDIR", core.RoleNone, true},
	14: {"RENAME", core.RoleNone, true},
	15: {"LINK", core.RoleNone, true},
	16: {"READDIR", core.RoleNone, false},
	17: {"READDIRPLUS", core.RoleNone, false},
	18: {"FSSTAT", core.RoleNone, false},
	19: {"FSINFO", core.RoleNone, false},
	20: {"PATHCONF", core.RoleNone, false},
	21: {"COMMIT", core.RoleFlush, false},
}

// Each row of NFSv3's table carries its procedure's name, Role and Cacheable:
// a row that should run while draining, or be cached, and does not fails here.
func TestEachRowsColumns(t *testing.T) {
	for code, row := range Table(&Handlers{}).Ops {
		want, ok := columns[code]
		if !ok {
			t.Errorf("procedure %d (%s) is not an NFSv3 procedure", code, row.Name)
			continue
		}
		if row.Name != want.name {
			t.Errorf("procedure %d is named %q, want %q", code, row.Name, want.name)
		}
		if row.Role != want.role {
			t.Errorf("%s's Role is %d, want %d", want.name, row.Role, want.role)
		}
		if row.Cacheable != want.cacheable {
			t.Errorf("%s's Cacheable is %v, want %v", want.name, row.Cacheable, want.cacheable)
		}
	}
}
