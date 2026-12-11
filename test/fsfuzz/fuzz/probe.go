//go:build linux

package fuzz

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// probeError names the side a failed check ran on, so Probe can tell a
// settling reference from a DittoFS answer.
type probeError struct {
	side string
	err  error
}

func (e *probeError) Error() string { return e.err.Error() }
func (e *probeError) Unwrap() error { return e.err }

// refOnly are the probes that check the client and the reference, not
// DittoFS: whether the server, rather than the client, decides access is a
// property of the mount options, the same for both, and of Samba's
// configuration. On DittoFS the same behaviour is under test, so a failure
// there is a divergence for the rounds to find, not a broken fixture.
var refOnly = map[string]bool{
	"the server refuses alice a read the mode would allow": true,
	"the server lets bob read":                             true,
}

// Probe runs DESIGN.md §3.6's checks. A failed check means the fixture cannot
// tell the two servers apart for the reason it was written for, so nothing
// may run.
//
// The member servers' user and ACL state settles slightly after their ready
// marker. A check that fails is retried from the start on fresh sessions over
// remounted shares, for a bounded time; a fixture that is actually misbuilt
// still fails at the deadline.
func (r *Runner) Probe() error {
	if r.env.Proto == "nfs" {
		return r.probeNFS()
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		err := r.probeOnce()
		if err == nil {
			return nil
		}
		// Only a reference side may be settling. A real DittoFS side's
		// failure is the fixture's answer, not something to wait out.
		retry := r.env.Dut == "ref"
		var pe *probeError
		if errors.As(err, &pe) && pe.side == SideRef {
			retry = true
		}
		if !retry || time.Now().After(deadline) {
			return err
		}
		r.Close()
		if r.hooks != nil {
			_ = r.hooks.Remount(r.mountedOpts())
		}
		time.Sleep(time.Second)
	}
}

func (r *Runner) probeOnce() error {
	const dir = "probe"
	for _, side := range sides {
		r.removeTree(side, filepath.Join(r.root(side), dir))
	}
	defer func() {
		r.Close()
		for _, side := range sides {
			r.removeTree(side, filepath.Join(r.root(side), dir))
		}
	}()
	sdOf := func(text string) []byte {
		d, err := r.resolver.Parse(text)
		if err != nil {
			panic(err)
		}
		b, err := d.Marshal()
		if err != nil {
			panic(err)
		}
		return b
	}
	expect := func(what, user string, req Request, want int) error {
		on := sides
		if refOnly[what] {
			on = []string{SideRef}
		}
		for _, side := range on {
			q := req
			q.Side = side
			q.Path = filepath.Join(r.root(side), dir, req.Path)
			if q.Op == "open" {
				q.Slot2 = side + ":" + user + ".probe"
			}
			if q.Slot != "" {
				q.Slot = side + ":" + req.Slot
			}
			// A user's first write can race the member server's user and ACL
			// state after its start, and Samba answers EACCES until that is
			// there. Poll the session step itself for a bounded time.
			deadline := time.Now().Add(15 * time.Second)
			for {
				rep := r.call(user, &q)
				session := strings.HasSuffix(what, "has a session")
				// A reference side may still be settling; a real DittoFS
				// side's answer is reported unchanged.
				settling := r.env.Dut == "ref" || side == SideRef
				if rep.Fatal == "" && (rep.Errno == want || session && settling && rep.Errno == int(unix.EEXIST)) {
					break
				}
				if !session || !settling || time.Now().After(deadline) {
					return &probeError{side: side, err: fmt.Errorf("probe %q on %s: got %s%s, want %s", what, side, errName(rep.Errno), rep.Fatal, errName(want))}
				}
				// The failed attempt left workers on a mount whose sessions the
				// server refused; drop them and mount both shares again.
				r.Close()
				if r.hooks != nil {
					_ = r.hooks.Remount(r.mountedOpts())
				}
				time.Sleep(500 * time.Millisecond)
			}
		}
		return nil
	}
	steps := []struct {
		what, user string
		req        Request
		want       int
	}{
		{"admin creates the probe directory", "admin", Request{Op: "mkdir", Path: "", Mode: 0o777}, 0},
		{"admin opens the probe directory to everyone", "admin", Request{Op: "setacl", Path: "", Part: "dacl", SD: sdOf("D:(A;OICI;FA;;;WD)")}, 0},
	}
	for _, u := range []string{"alice", "bob", "carol", "admin"} {
		steps = append(steps,
			struct {
				what, user string
				req        Request
				want       int
			}{u + " has a session", u, Request{Op: "mkdir", Path: u, Mode: 0o777}, 0})
	}
	steps = append(steps, []struct {
		what, user string
		req        Request
		want       int
	}{
		{"a file", "admin", Request{Op: "open", Path: "denied", Flags: unix.O_CREAT | unix.O_RDWR, Mode: 0o644}, 0},
		{"the file is closed", "admin", Request{Op: "close", Slot: "admin.probe"}, 0},
		{"deny alice read", "admin", Request{Op: "setacl", Path: "denied", Part: "dacl", SD: sdOf("D:(D;;FR;;;alice)(A;;FA;;;WD)")}, 0},
		{"the server refuses alice a read the mode would allow", "alice", Request{Op: "open", Path: "denied", Flags: unix.O_RDONLY}, int(unix.EACCES)},
		{"allow bob read only", "admin", Request{Op: "setacl", Path: "denied", Part: "dacl", SD: sdOf("D:(A;;FR;;;bob)(A;;FA;;;Administrator)")}, 0},
		{"the server lets bob read", "bob", Request{Op: "open", Path: "denied", Flags: unix.O_RDONLY}, 0},
		{"the descriptor reads back", "admin", Request{Op: "getacl", Path: "denied", Part: "ntsd"}, 0},
		{"a lock file", "alice", Request{Op: "open", Path: "alice/lockf", Flags: unix.O_CREAT | unix.O_RDWR, Mode: 0o644}, 0},
		{"the lock file has content", "alice", Request{Op: "pwrite", Slot: "alice.probe", Off: 0, Len: 20, Data: "ones"}, 0},
		{"alice locks it", "alice", Request{Op: "lock", Slot: "alice.probe", LockType: unix.F_WRLCK, Off: 0, Len: 10}, 0},
		{"bob opens it", "bob", Request{Op: "open", Path: "alice/lockf", Flags: unix.O_RDWR}, 0},
		// decision: the probe writes over the lock rather than taking a
		// conflicting one. The cifs client keeps the locks every open of
		// an inode holds on its mount and refuses a conflicting lock
		// itself, before either server sees it, while a write with
		// cache=none goes to the server unchecked. A write, not a read:
		// Samba's default strict locking skips the check of a read made
		// under a read oplock, which bob may hold. So a lock-against-lock
		// conflict between two slots of a plan is settled by the client on
		// both sides alike (DESIGN.md §7.5); probe it again once each user
		// has a mount, or a client, of its own.
		{"the server refuses bob a write over alice's lock", "bob", Request{Op: "pwrite", Slot: "bob.probe", Off: 5, Len: 10, Data: "zero"}, int(unix.EACCES)},
		{"alice closes", "alice", Request{Op: "close", Slot: "alice.probe"}, 0},
		{"bob closes", "bob", Request{Op: "close", Slot: "bob.probe"}, 0},
		{"DOS attributes can be set", "alice", Request{Op: "setdosattr", Path: "alice/lockf", Attrs: 0x2}, 0},
		{"the admin reads a SACL on the reference", "admin", Request{Op: "noop"}, 0},
	}...)
	for _, s := range steps {
		if err := expect(s.what, s.user, s.req, s.want); err != nil {
			return err
		}
	}
	// The reference only: the security privilege took effect (§7.6). DittoFS
	// is not probed for it: there a refusal is a finding.
	rep := r.call("admin", &Request{Side: SideRef, Op: "getacl", Path: filepath.Join(r.root(SideRef), dir, "denied"), Part: "ntsd_full"})
	if rep.Errno != 0 {
		return &probeError{side: SideRef, err: fmt.Errorf("probe: the admin cannot read a SACL on the reference (%s): the security privilege is not granted", errName(rep.Errno))}
	}
	for _, side := range sides {
		rep := r.call("admin", &Request{Side: side, Op: "getdosattr", Path: filepath.Join(r.root(side), dir, "alice/lockf")})
		if rep.Errno != 0 || le32(rep.Out.Bytes)&0x2 == 0 {
			return &probeError{side: side, err: fmt.Errorf("probe: HIDDEN did not read back on %s", side)}
		}
	}
	return nil
}

// probeNFS checks that each AUTH_SYS user can create and remove a file on
// both mounts, and that the admin's chown is honoured, before any round runs.
func (r *Runner) probeNFS() error {
	deadline := time.Now().Add(90 * time.Second)
	for {
		err := r.probeNFSOnce()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		r.Close()
		time.Sleep(time.Second)
	}
}

func (r *Runner) probeNFSOnce() error {
	const dir = "probe"
	for _, side := range sides {
		r.removeTree(side, filepath.Join(r.root(side), dir))
	}
	defer func() {
		r.Close()
		for _, side := range sides {
			r.removeTree(side, filepath.Join(r.root(side), dir))
		}
	}()
	for _, side := range sides {
		path := filepath.Join(r.root(side), dir)
		if rep := r.call("admin", &Request{Side: side, Op: "mkdir", Path: path, Mode: 0o777}); rep.Errno != 0 || rep.Fatal != "" {
			return fmt.Errorf("probe on %s: mkdir: %s%s", side, errName(rep.Errno), rep.Fatal)
		}
		if rep := r.call("admin", &Request{Side: side, Op: "chmod", Path: path, Mode: 0o777}); rep.Errno != 0 || rep.Fatal != "" {
			return fmt.Errorf("probe on %s: chmod: %s%s", side, errName(rep.Errno), rep.Fatal)
		}
	}
	for _, u := range []string{"alice", "bob", "carol", "admin"} {
		for _, side := range sides {
			path := filepath.Join(r.root(side), dir, u)
			if rep := r.call(u, &Request{Side: side, Op: "mkdir", Path: path, Mode: 0o700}); rep.Errno != 0 || rep.Fatal != "" {
				return fmt.Errorf("probe %q on %s: got %s%s, want OK", u+" has a session", side, errName(rep.Errno), rep.Fatal)
			}
			if rep := r.call(u, &Request{Side: side, Op: "rmdir", Path: path}); rep.Errno != 0 || rep.Fatal != "" {
				return fmt.Errorf("probe %q on %s: rmdir: %s%s", u+" removes its file", side, errName(rep.Errno), rep.Fatal)
			}
		}
	}
	for _, side := range sides {
		one := filepath.Join(r.root(side), dir, "lockf")
		slot := side + ":alice.probe"
		if rep := r.call("alice", &Request{Side: side, Op: "open", Path: one, Flags: unix.O_CREAT | unix.O_RDWR, Mode: 0o644, Slot2: slot}); rep.Errno != 0 || rep.Fatal != "" {
			return fmt.Errorf("probe on %s: open lock file: %s%s", side, errName(rep.Errno), rep.Fatal)
		}
		if rep := r.call("alice", &Request{Side: side, Op: "lock", Slot: slot, LockType: unix.F_WRLCK, Off: 0, Len: 1}); rep.Errno != 0 || rep.Fatal != "" {
			return fmt.Errorf("probe on %s: lock: %s%s", side, errName(rep.Errno), rep.Fatal)
		}
		_ = r.call("alice", &Request{Side: side, Op: "unlock", Slot: slot, Off: 0, Len: 1})
		_ = r.call("alice", &Request{Side: side, Op: "close", Slot: slot})
	}
	for _, side := range sides {
		path := filepath.Join(r.root(side), dir, "owned")
		if rep := r.call("admin", &Request{Side: side, Op: "mkdir", Path: path, Mode: 0o755}); rep.Errno != 0 {
			return fmt.Errorf("probe on %s: mkdir owned: %s", side, errName(rep.Errno))
		}
		rep := r.call("admin", &Request{Side: side, Op: "chown", Path: path, UID: 20001, GID: 20001})
		if rep.Errno != 0 {
			return fmt.Errorf("probe on %s: chown: %s", side, errName(rep.Errno))
		}
		rep = r.call("alice", &Request{Side: side, Op: "stat", Path: path})
		if rep.Errno != 0 || rep.Out == nil || rep.Out.Stat == nil || rep.Out.Stat.UID != 20001 {
			return fmt.Errorf("probe on %s: alice's file does not report her uid", side)
		}
	}
	return nil
}
