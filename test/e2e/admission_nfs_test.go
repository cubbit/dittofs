//go:build e2e && unix

package e2e

import (
	"testing"

	"github.com/cubbit/dittofs/test/e2e/framework"
	"github.com/cubbit/dittofs/test/e2e/helpers"
)

// Every admission row over an NFSv3 and an NFSv4.1 mount by the kernel's
// client, each account presenting its uid and its groups' gids over AUTH_SYS:
// a share created through the API refuses alice until she is granted; alice
// granted none is refused though her group holds read, and reads, without
// writing, once her own grant is deleted; and the bootstrap administrator, as
// uid 0, and an account of each role are refused a share they hold no grant
// on. One mount serves a row's steps, so a grant written or deleted between
// two steps must reach a client that mounted before it.
//
// decision: a refusal is asserted at the account's first access through the
// mount, never at the mount itself. The server refuses a caller no grant
// admits at MNT as at every later call, but a kernel client sends MNT with the
// credentials of the process running mount, which is root whatever account
// then uses the share, so no mount carries alice's uid. NFSv4.1 has no MNT:
// the client opens its session and walks to the share with the same root
// credentials, so its mount carries no account's uid either. The mount is made
// by root holding the mount group, which every share grants read, and
// "refused" means the account cannot list the share's root, the first thing a
// client reaches. Assert the mount's own refusal once a client is found that
// mounts as the account.
func TestAdmissionNFS(t *testing.T) {
	for _, vers := range []string{"3", "4.1"} {
		t.Run("nfs"+vers, func(t *testing.T) { admissionRows(t, vers) })
	}
}

func admissionRows(t *testing.T, vers string) {
	for _, c := range helpers.Admission() {
		t.Run(c.Row, func(t *testing.T) {
			sh, steps := c.Arrange(t)
			m, err := helpers.MountNFS(t, sh, vers, "sys")
			if err != nil {
				t.Fatalf("mounting %s over NFSv%s as root in the mount group, which the share grants read: %v", sh.Name, vers, err)
			}
			openRoot(t, sh, m)
			for _, st := range steps {
				if st.Change != nil {
					st.Change(t)
				}
				for _, e := range st.Want {
					if got := helpers.Reach(t, m, e.Who); got != e.Want {
						t.Errorf("%s: %s, uid %d with gids %v, reaches %s over NFSv%s as %q, want %q",
							st.Name, e.Who.Name, e.Who.UID, e.Who.GIDs, sh.Name, vers, got, e.Want)
					}
					if e.Who.ID == "" { // the bootstrap administrator, which the table gives no record
						noSpelling(t, sh, e.Who.Name)
					}
				}
			}
		})
	}
}

// openRoot lets every caller the share admits create in its root, as an
// operator lays out a new share: the root is owned by nobody with mode 0755,
// so only a privileged caller writes there, and an account granted
// read-write would otherwise read as granted read. Root in a group granted
// read-write for the purpose changes the mode through the mount m, and the
// group's grant is deleted again, so the row's steps run on the grants the
// row wrote. That change succeeding also shows the mount serves an admitted
// caller, so a refusal that follows is the account's own.
func openRoot(t *testing.T, sh helpers.Share, m *framework.Mount) {
	t.Helper()
	layout := helpers.NewGroup(t, "layout")
	helpers.Grant(t, sh, layout.ID, helpers.ReadWrite)
	if err := framework.ChmodAsUID(t, 0, layout.GID, 0o777, m.Path); err != nil {
		t.Fatalf("opening the root of %s to every admitted caller, as root in a group granted read-write: %v", sh.Name, err)
	}
	helpers.Ungrant(t, sh, layout.ID)
}

// noSpelling reads the record of the user named name, the bootstrap
// administrator, back through the API, and fails t when it holds a uid or a
// Kerberos name, or when a grant on sh names it. The record the API serves
// has no gid and no SID to read.
func noSpelling(t *testing.T, sh helpers.Share, name string) {
	t.Helper()
	api := helpers.Start(t).API
	var id string
	for u, err := range api.Users().List(t.Context(), nil) {
		if err != nil {
			t.Fatalf("listing the users: %v", err)
		}
		if u.Spec.Name != name {
			continue
		}
		id = u.ID
		if u.Spec.UID != nil {
			t.Errorf("the record of %s holds uid %d, want none", name, *u.Spec.UID)
		}
		if u.Spec.Kerberos != "" {
			t.Errorf("the record of %s holds the Kerberos name %q, want none", name, u.Spec.Kerberos)
		}
	}
	if id == "" {
		t.Fatalf("no user is named %s, want the bootstrap administrator's record", name)
	}
	for g, err := range api.Grants(sh.ID).List(t.Context(), nil) {
		if err != nil {
			t.Fatalf("listing the grants on %s: %v", sh.Name, err)
		}
		if g.ID == id {
			t.Errorf("a grant on %s names %s, access %q, want none naming it", sh.Name, name, g.Spec.Access)
		}
	}
}
