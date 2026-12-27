package vfs

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// An open through the service is answered the durability and timeout it holds,
// not those it asked, its replay the same, and its session's end keeps the open
// only where the answer said so. Catches an answer that leaves them out, and an
// open kept though its client was told it is not durable.
func TestAnOpenAnswersTheDurabilityItHolds(t *testing.T) {
	const handles = openstate.GrantRead | openstate.GrantHandle
	for name, tc := range map[string]struct {
		file      string
		want      vfs.GrantKind
		ask, held vfs.Durability
	}{
		"durable under a lease caching handles": {"f", handles, entity.DurabilityDurable, entity.DurabilityDurable},
		"durable under a lease caching reads":   {"f", openstate.GrantRead, entity.DurabilityDurable, entity.DurabilityNone},
		"persistent under a lease caching reads": {
			"f", openstate.GrantRead, entity.DurabilityPersistent, entity.DurabilityPersistent,
		},
		"durable on a directory":    {"d", handles, entity.DurabilityDurable, entity.DurabilityNone},
		"persistent on a directory": {"d", handles, entity.DurabilityPersistent, entity.DurabilityNone},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNames(t)
			ctx := t.Context()
			n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o644))
			n.fs.Create(t, n.fs.Admin, n.fs.Root, "d", metadata.Dir(0o755))
			pc := n.smbClient(t, "pc", n.fs.Admin.Principal)
			pc.Session = vfs.SessionRef{ID: 1}
			req := durable(byName(n.fs.Root, tc.file, vfs.OpenExisting, entity.ReadData), 1)
			req.Durability, req.Lease, req.Want = tc.ask, vfs.LeaseKey{1}, tc.want
			kept := time.Duration(0)
			if tc.held != entity.DurabilityNone {
				kept = req.Timeout
			}
			holds := func(what string, r vfs.OpenResult, err error) {
				t.Helper()
				if err != nil || r.Durability != tc.held || r.Timeout != kept {
					t.Errorf("%s: durability %v for %v, %v; want %v for %v", what, r.Durability, r.Timeout, err, tc.held, kept)
				}
			}
			first, err := n.Open(ctx, pc, req)
			holds("the open", first, err)
			req.Replay = true
			again, err := n.Open(ctx, pc, req)
			holds("its replay", again, err)

			_, err = n.Disconnect(ctx, pc, pc.Client, pc.Session, vfs.SessionEnd{})
			n.must(t, err)
			pc.Session = vfs.SessionRef{ID: 2}
			back, err := n.Open(ctx, pc, vfs.OpenRequest{Dir: req.Dir, Name: req.Name, Reconnect: &first.Ref, CreateID: req.CreateID, Lease: req.Lease})
			if tc.held == entity.DurabilityNone {
				if !errors.Is(err, &vfs.StateError{Kind: vfs.StateNoReclaim}) {
					t.Errorf("a reconnect of an open told it is not durable: %v, want ErrState NoReclaim", err)
				}
				return
			}
			holds("its reconnect", back, err)
		})
	}
}

// A durable or a persistent open through the service states how long it is
// kept, and is asked by a caller wanting open IDs: without either it is
// refused, and no open is left. Catches an open kept with no end, and one no
// reconnect can name.
func TestADurableOpenStatesItsTimeoutAndWantsItsID(t *testing.T) {
	for name, d := range map[string]vfs.Durability{"durable": entity.DurabilityDurable, "persistent": entity.DurabilityPersistent} {
		t.Run(name, func(t *testing.T) {
			n := newNames(t)
			ctx := t.Context()
			n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o644))
			pc := n.smbClient(t, "pc", n.fs.Admin.Principal)
			pc.Session = vfs.SessionRef{ID: 1}
			req := durable(byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData), 1)
			req.Durability, req.Deny = d, entity.WriteData
			req.Lease, req.Want = vfs.LeaseKey{1}, openstate.GrantRead|openstate.GrantHandle
			endless := req
			endless.Timeout = 0
			if _, err := n.Open(ctx, pc, endless); !errors.Is(err, vfs.ErrInvalid) {
				t.Errorf("an open with no timeout: %v, want ErrInvalid", err)
			}
			unnamed := pc
			unnamed.Caps &^= vfs.WantOpenID
			if _, err := n.Open(ctx, unnamed, req); !errors.Is(err, vfs.ErrInvalid) {
				t.Errorf("an open by a caller wanting no open ID: %v, want ErrInvalid", err)
			}
			if _, err := n.Open(ctx, n.smbClient(t, "other-pc", n.fs.Admin.Principal), byName(n.fs.Root, "f", vfs.OpenExisting, entity.WriteData)); err != nil {
				t.Errorf("a write open after the refused ones: %v, want them to have left no deny mode", err)
			}
		})
	}
}

// A replayed create by another user of the client is refused ErrAccess, from
// another session of the client too, and leaves the open to its own user's
// replay. Catches the refusal answered as state held by another client, or as a
// create ID in use.
func TestAReplayByAnotherUserIsDenied(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o666))
	alice, bob := n.user(t, "alice", "", n.share, entity.AccessReadWrite), n.user(t, "bob", "", n.share, entity.AccessReadWrite)
	pc := n.smbClient(t, "pc", alice.Principal)
	pc.Session = vfs.SessionRef{ID: 1}
	req := durable(byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData), 1)
	first, err := n.Open(ctx, pc, req)
	n.must(t, err)
	req.Replay = true
	for _, session := range []uint64{1, 2} {
		his := smbCall(proven(bob.Principal, inLab))
		his.Client, his.Session = pc.Client, vfs.SessionRef{ID: session}
		if r, err := n.Open(ctx, his, req); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("bob's replay on session %d: open %v, %v; want ErrAccess", session, r.Ref.Open, err)
		}
	}
	if r, err := n.Open(ctx, pc, req); err != nil || r.Ref.Open != first.Ref.Open {
		t.Errorf("alice's replay after them: open %v, %v; want open %v", r.Ref.Open, err, first.Ref.Open)
	}
}

// An open whose app instance's version is not above that of another client's
// open is refused ErrInstanceVersion, a sharing violation of its own, and one
// that only meets a deny mode is refused as any other. Catches the refusal
// answered as a deny conflict alone, and every deny conflict as the version's.
func TestAnAppInstanceVersionIsRefusedAsItself(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o644))
	as := func(client string, version uint64) (vfs.Call, vfs.OpenRequest) {
		req := byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData)
		req.Deny = entity.ReadData
		req.Instance = vfs.AppInstance{ID: [16]byte{9}, Version: [2]uint64{0, version}}
		return n.smbClient(t, client, n.fs.Admin.Principal), req
	}
	pc, req := as("pc", 5)
	first, err := n.Open(ctx, pc, req)
	n.must(t, err)
	for _, version := range []uint64{4, 5} {
		other, req := as("other-pc", version)
		if _, err := n.Open(ctx, other, req); !errors.Is(err, vfs.ErrInstanceVersion) || !errors.Is(err, vfs.ErrShareViolation) {
			t.Errorf("version %d against 5: %v, want ErrInstanceVersion, an ErrShareViolation", version, err)
		}
	}
	other, plain := as("other-pc", 0)
	plain.Instance = vfs.AppInstance{}
	if _, err := n.Open(ctx, other, plain); !errors.Is(err, vfs.ErrShareViolation) || errors.Is(err, vfs.ErrInstanceVersion) {
		t.Errorf("an open of no app instance against the deny mode: %v, want ErrShareViolation alone", err)
	}
	if _, err := n.Read(ctx, pc, first.Ref, 0, make([]byte, 1)); err != nil {
		t.Errorf("a read through the first open after the refused ones: %v, want it held", err)
	}
	other, req = as("other-pc", 6)
	if _, err := n.Open(ctx, other, req); err != nil {
		t.Errorf("version 6 against 5: %v, want it to replace the first open", err)
	}
}
