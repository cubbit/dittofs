package ioctl

import (
	"encoding/binary"
	"errors"
	"testing"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// FuzzPipeWait reads any input of a pipe wait: it is answered at once, success
// where the name it states, as read here by offset, lies in the input and is a
// pipe's, and otherwise not found.
func FuzzPipeWait(f *testing.F) {
	const nameLengthAt, nameAt = 8, 14 // MS-FSCC 2.3.49
	whole := golden(f, "pipe-wait-request", false)
	f.Add(whole)
	f.Add(whole[:len(whole)-1])
	f.Add(whole[:nameAt-1])
	f.Add(append(whole[:len(whole):len(whole)], 'x', 0))
	f.Add(append(binary.LittleEndian.AppendUint32(make([]byte, nameLengthAt), 0xFFFFFFFF), 0, 0, 's', 0))
	f.Add(append(binary.LittleEndian.AppendUint32(make([]byte, nameLengthAt), 0), 0, 0))
	h := &Handlers{Pipe: func(name string) bool { return name == "srvsvc" }}
	f.Fuzz(func(t *testing.T, in []byte) {
		known := false
		if len(in) >= nameAt {
			if n := uint64(binary.LittleEndian.Uint32(in[nameLengthAt:])); n%2 == 0 && n <= uint64(len(in)-nameAt) {
				units := make([]uint16, n/2)
				for i := range units {
					units[i] = binary.LittleEndian.Uint16(in[nameAt+2*i:])
				}
				known = string(utf16.Decode(units)) == "srvsvc"
			}
		}
		out, err := h.pipeWait(t.Context(), &core.Request{Version: 0x0311, State: &protocol.State{Tree: &protocol.Tree{Pipe: true}}}, Call{Input: in})
		if out != nil || known != (err == nil) || err != nil && !errors.Is(err, vfs.ErrNotFound) {
			t.Fatalf("a wait whose input is % x is answered % x, %v; want its name found: %t", in, out, err, known)
		}
	})
}
