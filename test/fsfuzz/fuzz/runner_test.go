//go:build linux

package fuzz

import (
	"errors"
	"io"
	"math"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTimedRemount(t *testing.T) {
	now := time.Unix(100, 0)
	clock := func() time.Time { return now }
	d, err := timedRemount(func(map[string]string) error {
		now = now.Add(2 * time.Second)
		return nil
	}, nil, clock)
	if err != nil || d != 2*time.Second {
		t.Fatalf("successful remount: duration=%v err=%v, want 2s and nil", d, err)
	}
	now = time.Unix(100, 0)
	d, err = timedRemount(func(map[string]string) error {
		now = now.Add(3 * time.Second)
		return errors.New("refused")
	}, nil, clock)
	if err == nil || d != 3*time.Second {
		t.Fatalf("failed remount: duration=%v err=%v, want 3s and error", d, err)
	}
}

func TestApplyRemountTiming(t *testing.T) {
	r := &Runner{remounted: true, remountTime: 3 * time.Second}
	res := &Result{}
	r.applyRemountTiming(res)
	if !res.Remounted || res.Remount != 3*time.Second {
		t.Fatalf("remounted result: Remounted=%v Remount=%v", res.Remounted, res.Remount)
	}
	r.remounted, r.remountTime = false, 0
	same := &Result{}
	r.applyRemountTiming(same)
	if same.Remounted || same.Remount != 0 {
		t.Fatalf("same-set result: Remounted=%v Remount=%v", same.Remounted, same.Remount)
	}
}

func TestSweepEntrySkipped(t *testing.T) {
	for _, tc := range []struct {
		path, typ string
		want      bool
	}{
		{"d1/d0/d0/.__smb005B", "file", true},
		{"d1/d0/d0/.nfs0000000001", "file", true},
		{"w/x0001", "file", true},
		{"é/x0300", "file", true},
		{"F0/x0100", "file", true},
		{"d1/d0/x1499", "file", true},
		{"é/x0300", "dir", false},
		{"w/e0", "file", false},
		{"w/new", "file", false},
		{"w/x12", "file", false},
		{"w/xabcd", "file", false},
		{"w/x+123", "file", false},
		{"w/x-123", "file", false},
		{"w/x000a", "file", false},
		{"w/y0001", "file", false},
		{"w", "dir", false},
		{"d1/d0/d0/f1", "file", false},
	} {
		if got := sweepEntrySkipped(tc.path, tc.typ); got != tc.want {
			t.Errorf("sweepEntrySkipped(%q, %q) = %v, want %v", tc.path, tc.typ, got, tc.want)
		}
	}
}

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
	for _, id := range []int{20001, math.MaxUint32 - 1} {
		if _, err := NewRunner(Env{Users: map[string]UserCred{"alice": {UID: id, GID: id}}}, nil, io.Discard); err != nil {
			t.Fatalf("valid ids %d: %v", id, err)
		}
	}
}

func TestNFSAdminMayBeRoot(t *testing.T) {
	if _, err := NewRunner(Env{Proto: "nfs", Users: map[string]UserCred{"admin": {UID: 0, GID: 0, Groups: []int{21000}}}}, nil, io.Discard); err != nil {
		t.Fatalf("NFS admin at uid 0: %v", err)
	}
	for _, cred := range []UserCred{
		{UID: -1, GID: 20001},
		{UID: 0, GID: 20001},
		{UID: 20001, GID: math.MaxUint32},
		{UID: 20001, GID: 20001, Groups: []int{0}},
	} {
		if _, err := NewRunner(Env{Proto: "nfs", Users: map[string]UserCred{"alice": cred}}, nil, io.Discard); err == nil {
			t.Errorf("NFS alice %+v: accepted", cred)
		}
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
	for _, tc := range []struct {
		mode string
		want uint32
	}{
		{"KEEP_SIZE", unix.FALLOC_FL_KEEP_SIZE},
		{"0xFFFFFFFF", math.MaxUint32},
	} {
		req, err := r.resolveTree(1, "r1", SideRef, 1, step(tc.mode))
		if err != nil {
			t.Fatalf("valid mode %q: %v", tc.mode, err)
		}
		if req.Mode != tc.want {
			t.Fatalf("mode %q = %#x, want %#x", tc.mode, req.Mode, tc.want)
		}
	}
}

// A gen <=5 NFS run on a --vers 4.1 fixture reports the version it mounted,
// and a drawn version still wins.
func TestRunnerEffectiveOptionsUsesFixtureBase(t *testing.T) {
	r := &Runner{env: Env{Proto: "nfs", Vers: "4.1"}}
	if got := r.effectiveOptions(nil)["vers"]; got != "4.1" {
		t.Errorf("effective vers on a 4.1 fixture with no drawn vers: %q, want 4.1", got)
	}
	if got := r.effectiveOptions(map[string]string{"vers": "4.0"})["vers"]; got != "4.0" {
		t.Errorf("drawn vers did not win: %q, want 4.0", got)
	}
	smb := &Runner{env: Env{Proto: "smb"}}
	if got := smb.effectiveOptions(nil)["vers"]; got != "3.1.1" {
		t.Errorf("SMB effective vers: %q, want its default 3.1.1", got)
	}
}
