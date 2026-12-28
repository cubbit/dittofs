package srvsvc

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A server joined to a domain says so, as a member and not a controller.
func TestServerType(t *testing.T) {
	const alone, member = 0x00009003, 0x00009103
	for joined, want := range map[bool]uint32{false: alone, true: member} {
		if got := serverType(vfs.ServerNames{Joined: joined}); got != want {
			t.Errorf("the type of a server joined %v is %#x, want %#x", joined, got, want)
		}
	}
}
