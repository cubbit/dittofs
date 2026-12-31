package wkssvc

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A server joined to a domain answers its own name and then the domain's,
// which are one name on a server that is not.
func TestTheDomainFollowsTheName(t *testing.T) {
	for _, level := range arms {
		out := resources.Buf{B: make([]byte, 0, 1<<10)}
		m := wkstaGetInfoReply{level: level, names: &vfs.ServerNames{Computer: "NAS", Domain: "LAB", Joined: true}}
		if err := m.EncodeWire(0, &out); err != nil {
			t.Fatal(err)
		}
		name, domain := bytes.Index(out.B, []byte("N\x00A\x00S\x00")), bytes.Index(out.B, []byte("L\x00A\x00B\x00"))
		if name < 0 || domain < name {
			t.Errorf("level %d: the name is at %d and the domain at %d, want both, the name first", level, name, domain)
		}
	}
}
