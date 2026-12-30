package fixture

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/test/harness/registry"
)

// The grants follow RFC 29 §4.2: each of the fixture's users holds
// read-write; none on the default share, {user}'s
// read-write on it when the fixture mounts it over SMB, and {user}'s admin
// on a shares file's shares; {user2} holds none anywhere. Beside them,
// everyone holds read on a share that squashes root, by default or by name,
// so a squashed root can mount it, and read-write on one that squashes
// nobody; but none on a shares file's shares unless they are served over NFS.
func TestGrants(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    registry.Fixture
		want map[string]string
	}{
		{"the default share", registry.Fixture{Profile: "memory"}, map[string]string{everyone: "read"}},
		{"the fixture's users", registry.Fixture{Profile: "badger", Users: []string{"1", "self"}}, map[string]string{"dt-uid-1": "read-write", "dt-uid-self": "read-write", everyone: "read"}},
		{"served over NFS", registry.Fixture{Profile: "memory", NFS: registry.NFS{Version: "4.1"}}, map[string]string{everyone: "read"}},
		{"mounted over SMB", registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true, Mount: true}}, map[string]string{User: "read-write", everyone: "read"}},
		{"a shares file", registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true}, Shares: "s.yaml"}, map[string]string{User: "admin"}},
		{"a shares file whose shares squash nobody", registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true}, Shares: "s.yaml", Squash: "none"}, map[string]string{User: "admin"}},
		{"a shares file served over NFS too", registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true}, NFS: registry.NFS{Version: "export"}, Shares: "s.yaml"}, map[string]string{User: "admin", everyone: "read"}},
		{"a share that squashes root", registry.Fixture{Profile: "badger", NFS: registry.NFS{Options: "vers=4.1", FromOptions: true}, Users: []string{"self"}, Squash: "root"}, map[string]string{"dt-uid-self": "read-write", everyone: "read"}},
		{"a share that squashes everyone", registry.Fixture{Profile: "badger", Squash: "all"}, map[string]string{everyone: "read"}},
		{"a share that squashes nobody", registry.Fixture{Profile: "badger", Squash: "none", Users: []string{"1"}}, map[string]string{"dt-uid-1": "read-write", everyone: "read-write"}},
	} {
		if got := grants(tc.f); !maps.Equal(got, tc.want) {
			t.Errorf("%s: grants %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A share counts as applied only when every node reporting it applied it,
// at least one, and none refused it.
func TestApplied(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   apiv1.ShareStatus
		want bool
	}{
		{"no node reported", apiv1.ShareStatus{}, false},
		{"none of none", apiv1.ShareStatus{Applied: &apiv1.Applied{}}, false},
		{"none of one", apiv1.ShareStatus{Applied: &apiv1.Applied{Nodes: 0, Of: 1}}, false},
		{"refused", apiv1.ShareStatus{Applied: &apiv1.Applied{Nodes: 1, Of: 1}, Refused: 1}, false},
		{"one of one", apiv1.ShareStatus{Applied: &apiv1.Applied{Nodes: 1, Of: 1}}, true},
	} {
		if got := applied(tc.st); got != tc.want {
			t.Errorf("%s: applied %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Stop reports a dfs that exited before Stop as having ended before its
// cell, and one that didn't exit zero on SIGTERM as not stopped cleanly.
func TestStopResult(t *testing.T) {
	crash := errors.New("signal: killed")
	for _, tc := range []struct {
		name    string
		early   bool
		waitErr error
		want    string
	}{
		{"stopped cleanly", false, nil, ""},
		{"not zero on SIGTERM", false, crash, "did not stop cleanly on SIGTERM (signal: killed)"},
		{"exited first", true, crash, "exited before its cell ended (signal: killed)"},
		{"exited zero first", true, nil, "exited before its cell ended"},
	} {
		err := stopResult(tc.early, tc.waitErr, "dfs.log")
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: stopResult %v, want %q", tc.name, err, tc.want)
		}
	}
}

// What the node serves of a fixture: SMB without a mount, and NFS without a
// mount or mounted at any version, from this machine or from namespaced
// clients, with its users, on any profile but the S3 one; not an SMB mount,
// the S3 profile, a shares file or namespaced clients without NFS.
func TestUnserved(t *testing.T) {
	for _, tc := range []struct {
		f    registry.Fixture
		want string
	}{
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Users: []string{"1", "self"}}, ""},
		{registry.Fixture{Profile: "memory", NFS: registry.NFS{Version: "export"}, Squash: "none", Lease: "30s"}, ""},
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "3", Options: "noac,sync"}, Squash: "none", Users: []string{"65534"}}, ""},
		{registry.Fixture{Profile: "{profile}", NFS: registry.NFS{Version: "{nfs}"}}, ""},
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Options: "vers=3,tcp", FromOptions: true}}, ""},
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "4"}}, ""},
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "4.1"}}, ""},
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Options: "vers=4.2", FromOptions: true}}, ""},
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Options: "tcp", FromOptions: true}}, ""},
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "3"}, Client: "namespace"}, ""},
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Users: []string{"self"}, Client: "namespace", Clients: 2, RPCBind: "host"}, ""},
		{registry.Fixture{Profile: "badger-s3", NFS: registry.NFS{Version: "3"}}, "no remote store"},
		{registry.Fixture{Profile: "badger-s3", NFS: registry.NFS{Version: "4.1"}, Client: "namespace"}, "no remote store"},
		{registry.Fixture{Profile: "badger", SMB: registry.SMB{Enabled: true}}, ""},
		{registry.Fixture{Profile: "badger", SMB: registry.SMB{Enabled: true, Port: 445}, NFS: registry.NFS{Version: "4.1"}}, ""},
		{registry.Fixture{Profile: "badger", SMB: registry.SMB{Enabled: true, Mount: true}}, "mounts no share over SMB"},
		{registry.Fixture{Profile: "badger-s3", SMB: registry.SMB{Enabled: true}}, "no remote store"},
		{registry.Fixture{Profile: "badger-s3", NFS: registry.NFS{Version: "export"}}, "no remote store"},
		{registry.Fixture{Profile: "badger", SMB: registry.SMB{Enabled: true}, Shares: "shares.yaml", Reset: "each"}, ""},
		{registry.Fixture{Profile: "badger", Users: []string{"self"}, Client: "namespace", Clients: 2}, "only for a server that serves NFS"},
	} {
		if got := Unserved(&tc.f); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%+v: Unserved %q, want %q", tc.f, got, tc.want)
		}
	}
}

// A fixture the node can't serve yet is refused before anything starts,
// naming why, and so is one dt itself doesn't set up.
func TestStartRefusesUnsupported(t *testing.T) {
	for _, tc := range []struct {
		f    registry.Fixture
		want string
	}{
		{registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true, Mount: true}}, "mounts no share over SMB"},
		{registry.Fixture{Profile: "badger-s3"}, "no remote store"},
		{registry.Fixture{Profile: "badger-s3", NFS: registry.NFS{Version: "export"}, Users: []string{"1"}}, "no remote store"},
		{registry.Fixture{Profile: "badger-gcs"}, `the "badger-gcs" profile`},
		{registry.Fixture{Profile: "memory", Client: "namespace"}, "only for a server that serves NFS"},
	} {
		want := tc.want
		if tc.f.Client == "namespace" && runtime.GOOS != "linux" {
			// Where dt sets up no namespaced client, that refusal comes first,
			// whatever the server serves.
			want = "namespaced clients only on Linux"
		}
		out := t.TempDir()
		_, err := Start(t.Context(), tc.f, t.TempDir(), out, &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: Start returned %v, want a refusal naming %q", tc.f, err, want)
		}
		if why := Unsupported(&tc.f, runtime.GOOS); !strings.Contains(why, want) {
			t.Errorf("%+v: Unsupported %q, want it naming %q, so dt run and dt list skip it", tc.f, why, want)
		}
		if ents, _ := os.ReadDir(out); len(ents) != 0 {
			t.Errorf("%+v: the refused start left %s in its output directory, want nothing", tc.f, ents[0].Name())
		}
	}
}

// A copy into a drain reads its source to the end though every write to the
// file under it fails, as a write to a full device does, and keeps the first
// failure.
func TestDrainReadsPastAFailedWrite(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil { // every later write to it fails
		t.Fatal(err)
	}
	src, d := strings.NewReader(strings.Repeat("x", 1<<20)), &drain{w: f}
	if n, err := io.Copy(d, src); err != nil || src.Len() != 0 || d.err == nil {
		t.Errorf("copying 1 MiB into a drain over a closed file: copied %d, %d left unread, %v, kept failure %v; want all of it read, no error and the failure kept", n, src.Len(), err, d.err)
	}
}
