package nfswire

import (
	"testing"
)

// The statuses the in-process runs expect, each from its RFC: NFSv3's
// (RFC 1813 section 2.6) and MOUNT's (section 5.1.5) lead their replies,
// as a COMPOUND's own status leads its (RFC 8881 section 16.2.3).
const (
	stOK       = 0
	stNoEnt    = 2
	stExist    = 17
	stNotDir   = 20
	stNotEmpty = 66
	stNotSync  = 10002
	stBadCook  = 10003
	stTooSmall = 10005
)

// TestScriptsAgainstTheLoopbackServer runs each area script against the
// adapter over memory and reads every step's leading status against the
// one its RFC gives: a step that goes to the wrong procedure, carries
// arguments the server reads otherwise, or is answered another status fails
// here, naming the step, before any recording is made of it.
func TestScriptsAgainstTheLoopbackServer(t *testing.T) {
	for _, tc := range []struct {
		script string
		want   []stepStatus
	}{
		{"v3-names", []stepStatus{
			{"mount-mnt", stOK}, {"mkdir", stOK}, {"lookup-noent", stNoEnt},
			{"create-unchecked", stOK}, {"create-guarded", stOK}, {"create-exclusive", stOK},
			{"create-guarded-exist", stExist}, {"lookup", stOK}, {"lookup-notdir", stNotDir},
			{"symlink", stOK}, {"readlink", stOK}, {"link", stOK}, {"mkdir-sub", stOK},
			{"create-in-sub", stOK}, {"rmdir-notempty", stNotEmpty}, {"rename", stOK},
			{"remove", stOK}, {"remove-in-sub", stOK}, {"rmdir", stOK},
		}},
		{"v3-attrs", []stepStatus{
			{"mount-mnt", stOK}, {"mkdir", stOK}, {"create", stOK}, {"setattr", stOK},
			{"getattr", stOK}, {"setattr-guard", stOK}, {"setattr-guard-stale", stNotSync},
			{"access", stOK}, {"fsstat", stOK}, {"fsinfo", stOK}, {"pathconf", stOK},
		}},
		{"v3-io", []stepStatus{
			{"mount-mnt", stOK}, {"mkdir", stOK}, {"create", stOK}, {"write-unstable", stOK},
			{"write-data-sync", stOK}, {"write-file-sync", stOK}, {"commit", stOK}, {"read", stOK},
		}},
		{"v3-readdir", []stepStatus{
			{"mount-mnt", stOK}, {"mkdir", stOK}, {"create-a", stOK}, {"create-b", stOK},
			{"create-c", stOK}, {"readdir", stOK}, {"readdir-one", stOK},
			{"readdir-toosmall", stTooSmall}, {"readdir-bad-verf", stBadCook},
			{"readdirplus", stOK}, {"readdirplus-one", stOK},
			{"readdirplus-toosmall", stTooSmall}, {"readdirplus-bad-verf", stBadCook},
		}},
	} {
		t.Run(tc.script, func(t *testing.T) {
			addr := serve(t, allVersions)
			steps, err := run(t.Context(), addr, addr, tc.script)
			if err != nil {
				t.Fatalf("%s: %v", tc.script, err)
			}
			checkStatuses(t, steps, tc.want)
		})
	}
}

// stepStatus is one step's name and the status its reply leads with.
type stepStatus struct {
	name   string
	status uint32
}

// checkStatuses holds steps to want, in order: each step's name and the
// status word its body starts with.
func checkStatuses(t *testing.T, steps []step, want []stepStatus) {
	t.Helper()

	if len(steps) != len(want) {
		t.Fatalf("the run sent steps %v, want %d steps", stepNames(steps), len(want))
	}
	for i, w := range want {
		s := steps[i]
		if s.name != w.name {
			t.Fatalf("step %d is %q, want %q", i, s.name, w.name)
		}
		got, err := NewReader(s.body).Uint32()
		if err != nil {
			t.Fatalf("%s: the status: %v", s.name, err)
		}
		if got != w.status {
			t.Errorf("%s answered status %d, want %d", s.name, got, w.status)
		}
	}
}
