//go:build e2e && unix

package helpers

import (
	"encoding/json"
	"testing"

	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// Share is a share a test created: its ID, which grants name, and its name,
// which a client mounts.
type Share struct {
	ID   string
	Name string
}

// NewShare creates a share named after prefix, unique on the server, in the
// fixture's namespace, whose export policy offers AUTH_SYS and then Kerberos
// to every client and squashes nobody, and waits until the node applied it.
// Its one grant gives the mount group read, so MountNFS's own calls are
// admitted. The test's end deletes it.
//
// decision: nobody is squashed, so Admin()'s uid 0 reaches admission as
// root rather than as nobody, and a root bypass, which squashing would hide,
// shows as root reaching the share with no group.
//
// decision: a share is never one that admits nobody, as the mount, which
// runs as root, needs a grant, and the API grants root nothing. A row's
// "refused" therefore means refused to the accounts the row creates, which
// never hold the mount group. Grant root's mount another way, and drop this
// grant, if the API comes to name a share's anonymous principal or root.
func NewShare(t *testing.T, prefix string) Share {
	t.Helper()
	return NewShareIn(t, prefix, served.Namespace())
}

// NewShareIn creates a share as NewShare does, in the namespace whose ID is
// namespace.
func NewShareIn(t *testing.T, prefix, namespace string) Share {
	t.Helper()
	return newShare(t, prefix, namespace, apiv1.ExportPolicySpec{Flavors: []string{"sys", "kerberos"}})
}

// NewKerberosShare creates a share as NewShare does, whose export policy
// lists AUTH_SYS and Kerberos and admits only a caller a ticket proves, so it
// offers Kerberos alone: the proof floor, not the list, keeps AUTH_SYS out.
func NewKerberosShare(t *testing.T, prefix string) Share {
	t.Helper()
	return newShare(t, prefix, served.Namespace(), apiv1.ExportPolicySpec{Flavors: []string{"sys", "kerberos"}, MinProof: "ticket"})
}

// newShare creates the share NewShare describes, in namespace, under the
// flavours and proof policy names.
func newShare(t *testing.T, prefix, namespace string, policy apiv1.ExportPolicySpec) Share {
	t.Helper()
	c := Start(t).API
	ctx, cancel := call()
	defer cancel()
	name := unique(prefix)
	policy.Squash, policy.Clients = "none", []apiv1.ClientRule{}
	sh, err := c.CreateShare(ctx, apiv1.NewShare{
		Spec:         apiv1.ShareSpec{Name: name, Path: "/" + name, Namespace: namespace},
		ExportPolicy: policy,
	})
	if err != nil {
		t.Fatalf("creating the share %s: %v", name, err)
	}
	t.Cleanup(func() { remove(t, "share "+name, Start(t).API.Shares(), sh.ID, "") })
	if err := served.WaitApplied(ctx, sh.ID); err != nil {
		t.Fatalf("waiting for the share %s: %v", name, err)
	}
	share := Share{ID: sh.ID, Name: name}
	Grant(t, share, mounter.ID, Read)
	return share
}

// Grant gives the principal whose ID is principal access on share, through a put that creates the grant, refused
// when the principal already holds one. The test's end deletes it unless
// Ungrant did.
func Grant(t *testing.T, share Share, principal string, access Access) {
	t.Helper()
	c := Start(t).API
	ctx, cancel := call()
	defer cancel()
	if _, err := c.Grants(share.ID).Put(ctx, principal, apiv1.GrantSpec{Access: string(access)}, "*"); err != nil {
		t.Fatalf("granting %s %s on the share %s: %v", principal, access, share.Name, err)
	}
	t.Cleanup(func() {
		remove(t, "grant of "+principal+" on "+share.Name, Start(t).API.Grants(share.ID), principal, "")
	})
}

// Ungrant deletes the grant the principal whose ID is principal holds on
// share, failing t when it holds none.
func Ungrant(t *testing.T, share Share, principal string) {
	t.Helper()
	c := Start(t).API
	ctx, cancel := call()
	defer cancel()
	g, err := c.Grants(share.ID).Get(ctx, principal)
	if err == nil {
		_, err = c.Grants(share.ID).Delete(ctx, principal, g.ETag)
	}
	if err != nil {
		t.Fatalf("deleting the grant of %s on the share %s: %v", principal, share.Name, err)
	}
}

// NewNamespace creates a namespace on the fixture's remote store, under a
// prefix of its own, and returns its ID.
//
// decision: the namespace outlives the test, on the server the run's end
// stops: a share in it, once deleted, stays removing, and so names it, until
// its deletion's operation ends, which it cannot yet, and a namespace a share
// names is not deleted. Delete it at the test's end once that operation ends.
func NewNamespace(t *testing.T) string {
	t.Helper()
	c := Start(t).API
	ctx, cancel := call()
	defer cancel()
	cur, err := c.Namespaces().Get(ctx, served.Namespace())
	if err != nil {
		t.Fatalf("reading the fixture's namespace: %v", err)
	}
	prefix, err := json.Marshal(unique("e2e") + "/")
	if err != nil {
		t.Fatal(err)
	}
	ns, err := c.Namespaces().Create(ctx, apiv1.NamespaceSpec{
		Store: cur.Spec.Store,
		// The store's chain is the fixture namespace's, so is whether it encrypts.
		Settings: map[string]json.RawMessage{"remote.prefix": prefix, "encrypts": cur.Spec.Settings["encrypts"]},
	})
	if err != nil {
		t.Fatalf("creating a namespace on the store %s: %v", cur.Spec.Store, err)
	}
	return ns.ID
}
