package clisuite

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
)

// storeRows are the rows of the remote store, namespace, adapter and
// setting commands. The settings table declares the remote store's, the
// namespace's and the adapters' sections, so their writes are taken; a row
// that only reads still reads what the test wrote through the store.
func storeRows() []row {
	return []row{
		{name: "setting set of a key the settings table does not declare prints the refusal and exits non-zero", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			refused(t, run, "unknown_key", "clisuite.undeclared", "setting", "set", "installation", "clisuite.undeclared", "1")
		}},
		// The adapter stays disabled, so the node binds no port for the write.
		{name: "adapter set writes a setting the settings table declares", run: func(t *testing.T, run Runner, _ Server, c *client.Client) {
			mustRun(t, run, "adapter", "set", "nfs", "--setting", "port=23049")
			got, err := c.Adapters().Get(t.Context(), "nfs")
			if err != nil || got.Spec.Enabled || string(got.Spec.Settings["port"]) != "23049" {
				t.Errorf("adapter set nfs --setting port=23049: read back %+v (%v), want port 23049, disabled", got.Spec, err)
			}
		}},
		{name: "store create writes the store, its settings and its credential's reference", run: func(t *testing.T, run Runner, _ Server, c *client.Client) {
			id := createStore(t, run)
			got, err := c.Stores().Get(t.Context(), id)
			if err != nil || string(got.Spec.Settings["remote.endpoint"]) != `"https://s3.example.com"` || string(got.Spec.Settings["remote.bucket"]) != `"builds"` || got.Spec.Credential == nil {
				t.Errorf("store create: read back endpoint %s, bucket %s, credential %v (%v), want https://s3.example.com, builds and a credential",
					got.Spec.Settings["remote.endpoint"], got.Spec.Settings["remote.bucket"], got.Spec.Credential, err)
			}
		}},
		{name: "store create leaving a required key out prints the refusal naming the missing key", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			_, errOut, status := run(t.Context(), "store", "create", "--setting", "remote.endpoint=https://s3.example.com")
			for _, want := range []string{"400 required: ", "required and has no value", "(field remote.credential)"} {
				if status == 0 || !strings.Contains(errOut, want) {
					t.Errorf("store create with its endpoint alone: status %d, stderr %q, want non-zero and %q", status, errOut, want)
				}
			}
		}},
		{name: "store create with a value its section's rule refuses prints the refusal naming that key", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			_, errOut, status := run(t.Context(), "store", "create", "--setting", "remote.endpoint=http://s3.example.com", "--setting", "remote.bucket=builds",
				"--credential-file", secretFile(t, `{"access_key_id":"AKIDFAKE","secret_access_key":"a password"}`+"\n"))
			if status == 0 {
				t.Errorf("store create with an http endpoint: status 0, want it refused")
			}
			for _, want := range []string{"is not https", "(field remote.endpoint)"} {
				if !strings.Contains(errOut, want) {
					t.Errorf("store create with an http endpoint: stderr %q, want %q", errOut, want)
				}
			}
		}},
		{name: "namespace create writes the namespace and its prefix", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, c *client.Client) {
			store := s.putStore(t)
			var made apiv1.Namespace
			decodeJSON(t, mustRun(t, run, "namespace", "create", "--store", store, "--setting", "remote.prefix=builds/", "-o", "json"), &made)
			got, err := c.Namespaces().Get(t.Context(), made.ID)
			if err != nil || got.Spec.Store != store || string(got.Spec.Settings["remote.prefix"]) != `"builds/"` {
				t.Errorf("namespace create: read back store %s, prefix %s (%v), want store %s and the prefix builds/", got.Spec.Store, got.Spec.Settings["remote.prefix"], err, store)
			}
		}},
		{name: "setting get reads a record at the installation's scope and at a node's", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, _ *client.Client) {
			key := "clisuite.k" + uuid.NewString()[:8]
			node := s.Harness.NodeID()
			for scope, at := range map[string]entity.SettingScope{
				"installation":                     {Kind: entity.ScopeInstallation},
				"node:" + uuid.UUID(node).String(): {Kind: entity.ScopeNode, ID: node},
			} {
				value := `"at ` + scope + `"`
				if _, err := s.Harness.Store().ControlPlane().PutSetting(t.Context(), entity.Setting{Scope: at, Key: key, Value: []byte(value)}, 0); err != nil {
					t.Fatalf("put %s at %s: %v", key, scope, err)
				}
				var got apiv1.Setting
				decodeJSON(t, mustRun(t, run, "setting", "get", scope, key, "-o", "json"), &got)
				if got.ID != key || string(got.Spec.Value) != value {
					t.Errorf("setting get %s %s: got %s = %s, want %s", scope, key, got.ID, got.Spec.Value, value)
				}
			}
		}},
		{name: "setting set, get and unset a declared key", harnessOnly: true, run: func(t *testing.T, run Runner, _ Server, c *client.Client) {
			const key = "audit.retention"
			for _, v := range []string{"10000h", "10001h"} {
				mustRun(t, run, "setting", "set", "installation", key, v)
				got, err := c.Settings(client.ScopeInstallation, "").Get(t.Context(), key)
				if err != nil || string(got.Spec.Value) != `"`+v+`"` {
					t.Fatalf("setting set installation %s %s: read back %s (%v), want %q", key, v, got.Spec.Value, err, v)
				}
			}
			mustRun(t, run, "setting", "unset", "installation", key)
			if _, err := c.Settings(client.ScopeInstallation, "").Get(t.Context(), key); !isStatus(err, 404) {
				t.Errorf("setting unset installation %s: read back %v, want 404", key, err)
			}
		}},
		{name: "setting get of a scope no kind names is refused naming it", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			_, errOut, status := run(t.Context(), "setting", "get", "cluster:x", "api.session_lifetime")
			if status == 0 || !strings.Contains(errOut, `scope "cluster:x"`) {
				t.Errorf("setting get cluster:x: status %d, stderr %q, want non-zero naming the scope", status, errOut)
			}
		}},
		{name: "store get and delete a store written through the store", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, c *client.Client) {
			id := s.putStore(t)
			var got apiv1.Store
			decodeJSON(t, mustRun(t, run, "store", "get", id, "-o", "json"), &got)
			if got.ID != id || string(got.Spec.Settings["remote.endpoint"]) != `"https://s3.example.com"` {
				t.Errorf("store get %s: got %+v, want its endpoint", id, got)
			}
			if out := mustRun(t, run, "store", "get", id); !strings.Contains(out, " https://s3.example.com ") {
				t.Errorf("store get %s: table %q, want the endpoint unquoted", id, out)
			}
			mustRun(t, run, "store", "delete", id, "--force")
			if _, err := c.Stores().Get(t.Context(), id); !isStatus(err, 404) {
				t.Errorf("store delete %s: read back %v, want 404", id, err)
			}
		}},
		{name: "store list lists a store written through the store", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, _ *client.Client) {
			id := s.putStore(t)
			var got []apiv1.Store
			decodeJSON(t, mustRun(t, run, "store", "list", "-o", "json"), &got)
			if n := len(slices.DeleteFunc(got, func(st apiv1.Store) bool { return st.ID != id })); n != 1 {
				t.Errorf("store list: listed store %s %d times, want once", id, n)
			}
		}},
		{name: "store update writes a setting of a store the CLI created", run: func(t *testing.T, run Runner, _ Server, c *client.Client) {
			id := createStore(t, run)
			mustRun(t, run, "store", "update", id, "--setting", "remote.region=eu-west-1")
			got, err := c.Stores().Get(t.Context(), id)
			if err != nil || string(got.Spec.Settings["remote.region"]) != `"eu-west-1"` {
				t.Errorf("store update %s --setting remote.region=eu-west-1: read back region %s (%v), want eu-west-1", id, got.Spec.Settings["remote.region"], err)
			}
		}},
		{name: "store delete without --force and no one to confirm deletes nothing", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, c *client.Client) {
			id := s.putStore(t)
			unconfirmed(t, run, "store", "delete", id)
			if _, err := c.Stores().Get(t.Context(), id); err != nil {
				t.Errorf("store delete %s unconfirmed: read back %v, want the store kept", id, err)
			}
		}},
		{name: "namespace delete without --force and no one to confirm deletes nothing", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, c *client.Client) {
			id := s.putNamespace(t)
			unconfirmed(t, run, "namespace", "delete", id)
			if _, err := c.Namespaces().Get(t.Context(), id); err != nil {
				t.Errorf("namespace delete %s unconfirmed: read back %v, want the namespace kept", id, err)
			}
		}},
		{name: "store set-credential prints the server's refusal until the store's capability check is built", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, _ *client.Client) {
			id := s.putStore(t)
			_, errOut, status := run(t.Context(), "store", "set-credential", id, "--credential-file", secretFile(t, `{"access_key_id":"AKIDFAKE","secret_access_key":"a password"}`+"\n"))
			if status == 0 || !strings.Contains(errOut, "409 unproven") || !strings.Contains(errOut, id) {
				t.Errorf("store set-credential %s: status %d, stderr %q, want non-zero, the store and the server's 409 unproven", id, status, errOut)
			}
		}},
		{name: "namespace list, get and delete a namespace written through the store", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, c *client.Client) {
			want := s.putNamespace(t)
			if out := mustRun(t, run, "namespace", "list"); !strings.Contains(out, want) {
				t.Errorf("namespace list: got %q, want a row for %s", out, want)
			}
			var got apiv1.Namespace
			decodeJSON(t, mustRun(t, run, "namespace", "get", want, "-o", "json"), &got)
			if got.ID != want {
				t.Errorf("namespace get %s: got %+v", want, got)
			}
			mustRun(t, run, "namespace", "delete", want, "--force")
			if _, err := c.Namespaces().Get(t.Context(), want); !isStatus(err, 404) {
				t.Errorf("namespace delete %s: read back %v, want 404", want, err)
			}
		}},
		{name: "adapter get prints the adapter its protocol names", run: func(t *testing.T, run Runner, _ Server, c *client.Client) {
			want, err := c.Adapters().Get(t.Context(), "nfs")
			if err != nil {
				t.Fatalf("read adapter nfs: %v", err)
			}
			var got apiv1.Adapter
			decodeJSON(t, mustRun(t, run, "adapter", "get", "nfs", "-o", "json"), &got)
			if got.ID != "nfs" || got.Spec.Enabled != want.Spec.Enabled {
				t.Errorf("adapter get nfs: got %+v, want %+v", got, want.Resource)
			}
		}},
		{name: "adapter list lists every protocol's adapter", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			var got []apiv1.Adapter
			decodeJSON(t, mustRun(t, run, "adapter", "list", "-o", "json"), &got)
			if len(got) != 2 || got[0].ID != "nfs" || got[1].ID != "smb" {
				t.Errorf("adapter list: got %+v, want nfs and smb", got)
			}
		}},
		{name: "adapter get of a protocol no adapter serves is refused", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			_, errOut, status := run(t.Context(), "adapter", "get", "ftp")
			if status == 0 || !strings.Contains(errOut, "adapter ftp") || !strings.Contains(errOut, "404 ") {
				t.Errorf("adapter get ftp: status %d, stderr %q, want non-zero and the server's 404 naming it", status, errOut)
			}
		}},
	}
}

// putStore writes a remote store through the store, as its endpoint and
// bucket settings, every key its section requires but the credential, and
// returns its ID.
func (s Server) putStore(t *testing.T) string {
	t.Helper()
	id := uuid.New()
	for key, value := range map[string]string{"remote.endpoint": `"https://s3.example.com"`, "remote.bucket": `"builds"`} {
		if _, err := s.Harness.Store().ControlPlane().PutSetting(t.Context(), entity.Setting{
			Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: id}, Key: key, Value: []byte(value),
		}, 0); err != nil {
			t.Fatalf("put a remote store's %s: %v", key, err)
		}
	}
	return id.String()
}

// createStore creates a remote store through the CLI, with every key its
// section requires and a credential, whose value its output must not hold,
// and returns its ID.
func createStore(t *testing.T, run Runner) string {
	t.Helper()
	const akid, secret = "AKIDFAKE", "a password"
	out := mustRun(t, run, "store", "create", "--setting", "remote.endpoint=https://s3.example.com", "--setting", "remote.bucket=builds",
		"--credential-file", secretFile(t, `{"access_key_id":"`+akid+`","secret_access_key":"`+secret+`"}`+"\n"), "-o", "json")
	for _, v := range []string{akid, secret} {
		if strings.Contains(out, v) {
			t.Errorf("store create -o json prints the credential's %q: %s", v, out)
		}
	}
	var made apiv1.Store
	decodeJSON(t, out, &made)
	return made.ID
}

// refused runs args, which the server refuses 400 with code for field,
// and fails the test unless the command exits non-zero printing itself, the
// code, the settings table's detail naming the unknown key and the field.
func refused(t *testing.T, run Runner, code, field string, args ...string) {
	t.Helper()
	_, errOut, status := run(t.Context(), args...)
	for _, want := range []string{"dfsctl " + strings.Join(args[:2], " ") + ": ", "400 " + code + ": ", "refused by the settings table: unknown key", "(field " + field + ")"} {
		if status == 0 || !strings.Contains(errOut, want) {
			t.Errorf("dfsctl %s: status %d, stderr %q, want non-zero and %q", strings.Join(args, " "), status, errOut, want)
		}
	}
}

// putNamespace writes a namespace through the store and returns its ID.
func (s Server) putNamespace(t *testing.T) string {
	t.Helper()
	id := entity.NamespaceID(uuid.New())
	if _, err := s.Harness.Store().ControlPlane().PutNamespace(t.Context(), entity.Namespace{ID: id, Store: uuid.New()}, 0); err != nil {
		t.Fatalf("put a namespace: %v", err)
	}
	return uuid.UUID(id).String()
}

// unconfirmed runs args, a delete with no --force and nothing on stdin to
// confirm it, and fails the test unless it is refused naming --force.
func unconfirmed(t *testing.T, run Runner, args ...string) {
	t.Helper()
	if _, errOut, status := run(t.Context(), args...); status == 0 || !strings.Contains(errOut, "pass --force") {
		t.Errorf("dfsctl %s: status %d, stderr %q, want it refused naming --force", strings.Join(args, " "), status, errOut)
	}
}

// decodeJSON decodes out, a resource dfsctl printed as JSON, into v.
func decodeJSON(t *testing.T, out string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(out), v); err != nil {
		t.Fatalf("decoding %q: %v", out, err)
	}
}
