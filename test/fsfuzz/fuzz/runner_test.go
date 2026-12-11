//go:build linux

package fuzz

import (
	"io"
	"math"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

func TestNewRunnerRefusesOutOfRangeIDs(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("the fixture ids need a 64-bit int")
	}
	for _, id := range []int64{-1, 0, math.MaxUint32, math.MaxUint32 + 1} {
		for _, tc := range []struct {
			name string
			cred UserCred
		}{
			{"uid", UserCred{UID: int(id), GID: 20001}},
			{"gid", UserCred{UID: 20001, GID: int(id)}},
		} {
			if _, err := NewRunner(Env{Users: map[string]UserCred{"alice": tc.cred}}, nil, io.Discard); err == nil {
				t.Errorf("%s %d: NewRunner accepted it", tc.name, id)
			}
		}
	}
	if _, err := NewRunner(Env{Users: map[string]UserCred{"alice": {UID: 20001, GID: 20001}}}, nil, io.Discard); err != nil {
		t.Fatalf("valid ids: %v", err)
	}
}

func TestResolveRefusesFallocateModeOver32Bits(t *testing.T) {
	r := &Runner{env: Env{RefRoot: "/r", DutRoot: "/d"}, resolver: testResolver()}
	step := func(mode string) Step {
		return Step{Op: "fallocate", Args: map[string]string{"path": "f0", "mode": mode, "off": "0", "len": "1"}}
	}
	if _, err := r.resolveTree(1, "r1", SideRef, 1, step("0x100000000")); err == nil {
		t.Fatal("a fallocate mode wider than 32 bits was accepted")
	}
	req, err := r.resolveTree(1, "r1", SideRef, 1, step("KEEP_SIZE"))
	if err != nil {
		t.Fatalf("valid mode: %v", err)
	}
	if req.Mode != unix.FALLOC_FL_KEEP_SIZE {
		t.Fatalf("mode = %#x, want %#x", req.Mode, unix.FALLOC_FL_KEEP_SIZE)
	}
}
