package node_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// rootShare creates a share through the API, in a namespace of its own on
// store, with root as its create's root, open read-write to loopback over
// AUTH_SYS; grants grantee read-write on it through the API, waits for the
// node to bind it, and returns its root's handle.
func (w *wired) rootShare(t *testing.T, store [16]byte, name string, root *apiv1.ShareRoot, grantee string) vfs.Handle {
	t.Helper()
	body := apiv1.NewShare{
		Spec:         apiv1.ShareSpec{Name: name, Path: "/" + name, Namespace: uuid.UUID(w.apiNamespace(t, w.admin.token, store)).String()},
		ExportPolicy: apiv1.ExportPolicySpec{Flavors: []string{"sys"}, Clients: []apiv1.ClientRule{{CIDR: "127.0.0.0/8", Access: "read-write"}}},
		Root:         root,
	}
	r := w.send(t, http.MethodPost, "/api/v1/shares", w.admin.token, body, idemKey()...)
	if r.status != http.StatusCreated {
		t.Fatalf("POST /api/v1/shares %s: answered %d %s, want 201", name, r.status, r.body)
	}
	var sh apiv1.Share
	if err := json.Unmarshal(r.body, &sh); err != nil {
		t.Fatalf("decode share %s: %v", name, err)
	}
	if r := w.send(t, http.MethodPut, "/api/v1/shares/"+sh.ID+"/grants/"+grantee, w.admin.token, map[string]any{"spec": apiv1.GrantSpec{Access: "read-write"}}, "If-None-Match", "*"); r.status != http.StatusOK && r.status != http.StatusCreated {
		t.Fatalf("grant %s read-write on %s: answered %d %s", grantee, name, r.status, r.body)
	}
	caughtUp(t, w.h)
	id, err := entity.ParseShareID(sh.ID)
	if err != nil {
		t.Fatalf("share %s's ID %q: %v", name, sh.ID, err)
	}
	got, _, err := w.h.Store().ShareIndex().Share(t.Context(), id)
	if err != nil {
		t.Fatalf("read share %s back: %v", name, err)
	}
	return entity.NewHandle(id, got.Root)
}

// create is a POST of v to path as the admin, wanting 201, decoded into out.
func (w *wired) create(t *testing.T, path string, v, out any) {
	t.Helper()
	r := w.send(t, http.MethodPost, path, w.admin.token, v, idemKey()...)
	if r.status != http.StatusCreated {
		t.Fatalf("POST %s: answered %d %s, want 201", path, r.status, r.body)
	}
	if err := json.Unmarshal(r.body, out); err != nil {
		t.Fatalf("decode POST %s's answer: %v", path, err)
	}
}

// RFC 23 §3.2, a share's root at create: a share created through the API
// with owner alice, group staff and mode 2775 has that root, and alice,
// granted read-write, creates a file in it through the filesystem service,
// the file taking staff by the root's setgid. The control: a share created
// without them has a root nobody owns, mode 0755, where alice's create is
// refused. The API refuses an owner naming no user, a group naming no
// group, and a mode that is not octal permission bits. Catches a create
// that drops the root's owner, group or mode on the way to the store.
func TestShareCreateSetsTheRootsOwnerGroupAndMode(t *testing.T) {
	w := newWired(t, true, nil)
	store := w.apiStore(t, w.admin.token)
	var alice apiv1.User
	w.create(t, "/api/v1/users", map[string]any{"spec": apiv1.UserSpec{Name: "alice"}}, &alice)
	var staff apiv1.Group
	w.create(t, "/api/v1/groups", map[string]any{"spec": apiv1.GroupSpec{Name: "staff"}}, &staff)
	if alice.Spec.UID == nil || staff.Spec.GID == nil {
		t.Fatalf("alice's uid %v and staff's gid %v: want both allocated", alice.Spec.UID, staff.Spec.GID)
	}

	for _, c := range []struct {
		what, field string
		root        apiv1.ShareRoot
	}{
		{"an owner naming no user", "root.owner", apiv1.ShareRoot{Owner: uuid.NewString()}},
		{"an owner naming a group", "root.owner", apiv1.ShareRoot{Owner: staff.ID}},
		{"a group naming no group", "root.group", apiv1.ShareRoot{Group: uuid.NewString()}},
		{"a mode not in octal", "root.mode", apiv1.ShareRoot{Mode: "rwxr-xr-x"}},
		{"a mode past the permission bits", "root.mode", apiv1.ShareRoot{Mode: "17777"}},
	} {
		body := apiv1.NewShare{
			Spec:         apiv1.ShareSpec{Name: "refused", Path: "/refused", Namespace: uuid.UUID(w.apiNamespace(t, w.admin.token, store)).String()},
			ExportPolicy: exportPolicy, Root: &c.root,
		}
		r := w.send(t, http.MethodPost, "/api/v1/shares", w.admin.token, body, idemKey()...)
		wantStatus(t, "POST /api/v1/shares with "+c.what, r, http.StatusBadRequest, "invalid")
		if !strings.Contains(string(r.body), c.field) {
			t.Errorf("POST /api/v1/shares with %s: answered %s, want it to name %s", c.what, r.body, c.field)
		}
	}
	if got := w.shareIDs(t); len(got) != 0 {
		t.Errorf("shares after the refused creates: %v, want none", got)
	}

	const setgidMode = 0o2775
	call := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofClaimed, Claims: vfs.Claims{UID: *alice.Spec.UID, GID: nobodyGID},
		Client: netip.MustParseAddr("127.0.0.1")}, Caps: vfs.NFSv3Caps}
	fs := w.h.Node().Service()

	owned := w.rootShare(t, store, "owned", &apiv1.ShareRoot{Owner: alice.ID, Group: staff.ID, Mode: "2775"}, alice.ID)
	root, err := fs.GetAttr(t.Context(), call, owned)
	if err != nil {
		t.Fatalf("GetAttr of the owned share's root as alice: %v", err)
	}
	if root.Owner.ID.String() != alice.ID || root.Group.ID.String() != staff.ID || root.Mode != setgidMode {
		t.Errorf("owned share's root: owner %v, group %v, mode %o; want alice %s, staff %s, %o", root.Owner.ID, root.Group.ID, root.Mode, alice.ID, staff.ID, setgidMode)
	}
	f, err := fs.Create(t.Context(), call, owned, []byte("report"), vfs.CreateArgs{Kind: vfs.CreateRegular})
	if err != nil {
		t.Fatalf("alice's create at the owned share's root: %v, want it to succeed", err)
	}
	if f.File.Group.ID.String() != staff.ID {
		t.Errorf("alice's file at the setgid root: group %v, want staff %s", f.File.Group.ID, staff.ID)
	}

	plain := w.rootShare(t, store, "plain", nil, alice.ID)
	root, err = fs.GetAttr(t.Context(), call, plain)
	if err != nil {
		t.Fatalf("GetAttr of the plain share's root as alice: %v", err)
	}
	if !root.Owner.IsZero() || !root.Group.IsZero() || root.Mode != entity.DefaultRootMode {
		t.Errorf("plain share's root: owner %v, group %v, mode %o; want nobody's, %o", root.Owner, root.Group, root.Mode, entity.DefaultRootMode)
	}
	if _, err := fs.Create(t.Context(), call, plain, []byte("report"), vfs.CreateArgs{Kind: vfs.CreateRegular}); !errors.Is(err, vfserr.ErrAccess) {
		t.Errorf("alice's create at the plain share's root: %v, want %v", err, vfserr.ErrAccess)
	}
}

// RFC 22 §5.1's share flags from the management API to the filesystem
// service: a share created with none answers none, and each flag, set alone
// in its export policy through the API, is the one flag Root and ListShares
// answer. Set beside hidden, it is still Root's answer, with Hidden true and
// no flag for it, and ListShares leaves the share out. Catches a flag dropped
// or crossed with another on the way in or out.
func TestSMBShareFlagsReachTheService(t *testing.T) {
	w := newWired(t, true, nil)
	var alice apiv1.User
	w.create(t, "/api/v1/users", map[string]any{"spec": apiv1.UserSpec{Name: "alice"}}, &alice)
	w.rootShare(t, w.apiStore(t, w.admin.token), "flagged", nil, alice.ID)
	id, err := uuid.Parse(alice.ID)
	if err != nil {
		t.Fatalf("alice's ID %q: %v", alice.ID, err)
	}
	fs := w.h.Node().Service()
	call := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofTicket, Client: netip.MustParseAddr("127.0.0.1"),
		Evidence: vfs.Evidence{Principal: entity.Principal{Kind: entity.PrincipalUser, ID: entity.PrincipalID(id)}}}, Caps: vfs.SMBCaps}
	check := func(what string, want vfs.SMBFlags, hidden bool) {
		t.Helper()
		_, info, err := fs.Root(t.Context(), call, vfs.ShareRef{Name: "flagged"})
		if err != nil || info.SMB != want || info.Hidden != hidden {
			t.Errorf("Root of a share with %s: flags %#02x, hidden %v, %v; want %#02x and %v", what, info.SMB, info.Hidden, err, want, hidden)
		}
		list, err := fs.ListShares(t.Context(), call, "")
		if err != nil {
			t.Fatalf("ListShares with a share with %s: %v", what, err)
		}
		if hidden {
			if len(list) != 0 {
				t.Errorf("ListShares with a share with %s: %+v, want none", what, list)
			}
			return
		}
		if len(list) != 1 || list[0].SMB != want {
			t.Errorf("ListShares with a share with %s: %+v, want it alone with flags %#02x", what, list, want)
		}
	}
	check("no flag set at its create", 0, false)

	path := "/api/v1/shares/" + w.shareIDs(t)[0] + "/export-policy"
	for _, c := range []struct {
		what string
		smb  apiv1.SMBShare
		want vfs.SMBFlags
	}{
		{"encrypt", apiv1.SMBShare{Encrypt: true}, vfs.SMBEncrypt},
		{"continuously available", apiv1.SMBShare{ContinuouslyAvailable: true}, vfs.SMBContinuouslyAvailable},
		{"guest", apiv1.SMBShare{Guest: true}, vfs.SMBGuest},
		{"access-based enumeration", apiv1.SMBShare{AccessBasedEnumeration: true}, vfs.SMBAccessBasedEnumeration},
	} {
		for _, hidden := range []bool{false, true} {
			what := c.what
			if c.smb.Hidden = hidden; hidden {
				what += " and hidden"
			}
			spec := apiv1.ExportPolicySpec{Flavors: []string{"sys"}, Clients: []apiv1.ClientRule{}, SMB: c.smb}
			tag := w.send(t, http.MethodGet, path, w.admin.token, nil).header.Get("ETag")
			if r := w.send(t, http.MethodPut, path, w.admin.token, map[string]any{"spec": spec}, "If-Match", tag); r.status != http.StatusOK {
				t.Fatalf("PUT an export policy with %s: answered %d %s, want 200", what, r.status, r.body)
			}
			caughtUp(t, w.h)
			check(what, c.want, hidden)
		}
	}
}
