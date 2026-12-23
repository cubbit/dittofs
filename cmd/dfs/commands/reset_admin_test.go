package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/install"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
)

// badgerLocked is the text of Badger's own refusal when another process
// holds its directory lock; Badger exports no error value for it.
const badgerLocked = "Another process is using this Badger database"

// dfs reset-admin over a store a running node holds is refused by Badger's
// directory lock and changes nothing. Once the node stops it resets the
// administrator: the password is printed, the account's not-before is after
// the time before the reset, and the audit record's actor is this host.
func TestResetAdminWhileANodeHoldsTheStore(t *testing.T) {
	h := nodetest.New(t)
	ctx := t.Context()
	cp := h.Store().ControlPlane()
	before, ok, err := cp.UserNamed(ctx, install.AdminName)
	if err != nil || !ok {
		t.Fatalf("UserNamed(%q): %v, %v; want the administrator", install.AdminName, ok, err)
	}
	if err := h.Node().Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	running := true
	t.Cleanup(func() {
		if running {
			_ = h.Node().Stop(context.Background())
		}
	})
	config := bootstrapFile{
		store: h.StoreDir(),
		node:  uuid.UUID(h.NodeID()).String(),
		key:   h.StorageKeyFile(),
		omit:  []string{"protocol"},
	}.write(t, t.TempDir())

	out, err := runDfs("reset-admin", "--config", config)
	if err == nil || !strings.Contains(err.Error(), badgerLocked) || out != "" {
		t.Fatalf("dfs reset-admin while the node runs: got %q, %v; want Badger's directory lock refusing it, nothing printed", out, err)
	}
	if got, _, err := cp.UserNamed(ctx, install.AdminName); err != nil || got.Generation != before.Generation {
		t.Errorf("administrator after the refused reset: generation %d, %v; want %d unchanged", got.Generation, err, before.Generation)
	}

	if err := h.Node().Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	running = false
	// The command runs on the system clock, so the store time it writes is
	// compared with the system clock's.
	t0 := time.Now()
	out, err = runDfs("reset-admin", "--config", config)
	if err != nil || !strings.Contains(out, "generated password") {
		t.Fatalf("dfs reset-admin with the node stopped: got %q, %v; want the generated password printed", out, err)
	}

	db, err := badgerkv.Open(badgerkv.Options{Dir: h.StoreDir(), NodeID: h.NodeID(), Clock: time.Now})
	if err != nil {
		t.Fatalf("reopen the store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st, err := metadata.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	cp = st.ControlPlane()
	after, _, err := cp.UserNamed(ctx, install.AdminName)
	if err != nil || after.Generation == before.Generation || !after.MustChange {
		t.Fatalf("administrator after the reset: generation %d, must-change %v, %v; want it rewritten with must-change", after.Generation, after.MustChange, err)
	}
	if !after.NotBefore.After(t0) {
		t.Errorf("not-before %v: want it after %v, the system clock before the reset", after.NotBefore, t0)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}

	recs := resetRecords(t, cp)
	if len(recs) != 1 {
		t.Fatalf("the reset's audit records: got %d, want one, the refused run writing none", len(recs))
	}
	if r := recs[0]; r.Actor != (entity.Principal{}) || r.ActorName != host || r.Credential != entity.HostCredential+host || r.Node != h.NodeID() {
		t.Errorf("audit actor: got %v %q %q node %v; want no account, the host %q and the node %v", r.Actor, r.ActorName, r.Credential, r.Node, host, h.NodeID())
	}
}

// An administrator with a uid needs keys.protocol for its NT hash while
// NTLM is on: a bootstrap without it refuses, naming the key, and prints
// nothing.
func TestResetAdminNamesAMissingProtocolKey(t *testing.T) {
	h := nodetest.New(t)
	ctx := t.Context()

	u := entity.User{
		Principal: entity.NewUser(), Name: "ops", Role: entity.RoleAdmin,
		IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "4000"}},
	}
	if _, err := h.Store().ControlPlane().PutUser(ctx, u, 0, entity.Alloc{RID: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.Node().Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	config := bootstrapFile{
		store: h.StoreDir(),
		node:  uuid.UUID(h.NodeID()).String(),
		key:   h.StorageKeyFile(),
		omit:  []string{"protocol"},
	}.write(t, t.TempDir())
	out, err := runDfs("reset-admin", "--config", config, "--name", "ops")
	if !errors.Is(err, install.ErrNoProtocolKey) || !strings.Contains(err.Error(), "keys.protocol is not set") || out != "" {
		t.Errorf("dfs reset-admin --name ops without keys.protocol: got %q, %v; want keys.protocol named, nothing printed", out, err)
	}
}

// resetRecords is the audit records cp holds of dfs reset-admin.
func resetRecords(t *testing.T, cp metadata.ControlPlane) []entity.AuditRecord {
	t.Helper()

	var recs []entity.AuditRecord

	for r, err := range cp.AuditRecords(t.Context(), entity.AuditFilter{}, nil) {
		if err != nil {
			t.Fatalf("AuditRecords: %v", err)
		}

		if bytes.Contains(r.Request, []byte("dfs reset-admin")) {
			recs = append(recs, r)
		}
	}

	return recs
}

// A bootstrap with no node.id over journal directories holding the copies:
// dfs reset-admin takes the node's identity from them, and its audit record
// names that node.
func TestResetAdminTakesTheIdentityFromTheCopies(t *testing.T) {
	in := installTwo(t, nodeUUID)
	b := in.b
	b.node = ""
	config := withJournals(t, in.dir, b, in.first, in.second)

	out, err := runDfs("reset-admin", "--config", config)
	if err != nil || !strings.Contains(out, "generated password") {
		t.Fatalf("dfs reset-admin with no node.id: got %q, %v; want the password printed", out, err)
	}

	db, err := badgerkv.Open(badgerkv.Options{Dir: b.store, NodeID: testNode, Clock: time.Now})
	if err != nil {
		t.Fatalf("reopen the store: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	st, err := metadata.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}

	recs := resetRecords(t, st.ControlPlane())
	if len(recs) != 1 || recs[0].Node != testNode {
		t.Errorf("the reset's audit records: %+v; want one, naming node %v", recs, testNode)
	}
}

// A node.id that differs from the copies refuses dfs reset-admin as it
// refuses a start, naming both directories, before the store is opened.
func TestResetAdminRefusesAnIdentityTheCopiesDoNotName(t *testing.T) {
	in := installTwo(t, nodeUUID)
	b := in.b
	b.node = otherNode
	config := withJournals(t, in.dir, b, in.first, in.second)
	before := snapshot(t, in.dir)

	out, err := runDfs("reset-admin", "--config", config)

	got := fmt.Sprint(err)
	if !strings.Contains(got, "node-id copy differs from the host file") ||
		!strings.Contains(got, in.first) || !strings.Contains(got, in.second) || out != "" {
		t.Errorf(
			"dfs reset-admin under another node.id: got %q, %v; "+
				"want the copies named, nothing printed",
			out,
			err,
		)
	}

	unchanged(t, in.dir, before)
}

// A copy that cannot be read refuses dfs reset-admin. A bootstrap that no
// longer lists that journal, keeping node.id, resets: the way out while a
// device is failing.
func TestResetAdminPastAnUnreadableCopy(t *testing.T) {
	in := installTwo(t, nodeUUID)

	name := filepath.Join(in.second, "node-id")
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(name, 0o700); err != nil {
		t.Fatal(err)
	}

	before := snapshot(t, in.dir)

	out, err := runDfs("reset-admin", "--config", in.config)

	got := fmt.Sprint(err)
	if !strings.Contains(got, "node-id copy cannot be read") ||
		!strings.Contains(got, in.second) || out != "" {
		t.Errorf(
			"dfs reset-admin over an unreadable copy: got %q, %v; want it named, nothing printed",
			out,
			err,
		)
	}

	unchanged(t, in.dir, before)

	config := withJournals(t, in.dir, in.b, in.first)

	out, err = runDfs("reset-admin", "--config", config)
	if err != nil || !strings.Contains(out, "generated password") {
		t.Errorf(
			"dfs reset-admin without that journal: got %q, %v; want the password printed",
			out,
			err,
		)
	}
}
