//go:build e2e && unix

// Package helpers drives the e2e tests' server: one DittoFS per package run,
// started through the harness's fixture on dfs init and dfs start, reached
// through the management API's client signed in as its administrator, with
// the accounts, groups, shares, grants and NFS mounts a test makes on it, each
// undone when the test ends.
package helpers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
	"github.com/cubbit/dittofs/test/e2e/framework"
	"github.com/cubbit/dittofs/test/harness/fixture"
	"github.com/cubbit/dittofs/test/harness/registry"
)

// served is the server Run started for the package's tests, and serverLog
// the file its output goes to.
var (
	served    *fixture.Server
	serverLog string
)

// mounter is the group every NFS mount presents and every share grants
// read, which Run creates on the server it starts.
var mounter Group

// binPath is the dfs Run built, which a test that runs a dfs command of its
// own reads through Binary.
var binPath string

// Server is the running server as a test reaches it.
type Server struct {
	Addr    string         // the address an NFS client mounts from
	NFSPort int            // 0 while the node names no NFS port
	API     *client.Client // signed in as the bootstrap administrator
	Metrics string         // the node's metrics listener, host and port
}

// Run is a package's TestMain: it builds dfs into a directory every user can
// read, starts one server from it as fixture f asks, runs m's tests, and
// stops the server. It returns the exit code.
func Run(m *testing.M, f registry.Fixture) int {
	code, err := run(m, f)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "e2e:", err)
		return 1
	}
	return code
}

// dataRoot is the directory every server's journal, keys and log go under;
// its metadata store is under the fixture's own home.
const dataRoot = "/tmp/dittofs-e2e"

// DataDir is a new directory for an installation's data, under the parent
// the server's own data has and so on the mount a host gave it, removed when
// the test ends. A test that starts dfs itself takes it in place of
// t.TempDir(), which the host may keep on a mount the journal refuses.
func DataDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(dataRoot, "test-")
	if err != nil {
		t.Fatalf("a directory for an installation's data: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func run(m *testing.M, f registry.Fixture) (int, error) {
	// decision: the binary and the server's data go under /tmp, which every
	// user can traverse, rather than under TMPDIR, which a developer shell
	// may make private: a test acting as another uid must reach both.
	bin, err := os.MkdirTemp("/tmp", "dittofs-e2e-bin-")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(bin) }()
	binPath = filepath.Join(bin, "dfs")
	if err := os.Chmod(bin, 0o755); err != nil {
		return 0, err
	}
	if err := buildDfs(binPath); err != nil {
		return 0, err
	}
	// The server's data has a parent of its own, so a host whose /tmp is on
	// a mount the journal refuses can mount one it accepts there.
	if err := os.MkdirAll(dataRoot, 0o755); err != nil {
		return 0, err
	}
	out, err := os.MkdirTemp(dataRoot, "server-")
	if err != nil {
		return 0, err
	}
	serverLog = filepath.Join(out, "dfs.log")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if served, err = fixture.Start(ctx, f, bin, out, os.Stderr); err != nil {
		// The log is printed, since nothing keeps out once the run ends.
		log, _ := os.ReadFile(serverLog)
		return 0, fmt.Errorf("starting the server: %w; its log:\n%s", err, log)
	}
	g, err := served.Client().Groups().Create(ctx, apiv1.GroupSpec{Name: "mount"})
	if err != nil || g.Spec.GID == nil {
		_ = served.Stop()
		return 0, fmt.Errorf("creating the mount group: answered %+v, %v; want the group with a gid", g.Spec, err)
	}
	mounter = Group{ID: g.ID, GID: *g.Spec.GID}
	code := m.Run()
	if err := served.Stop(); err != nil {
		return 0, fmt.Errorf("stopping the server: %w; its log is %s", err, serverLog)
	}
	_ = os.RemoveAll(out)
	return code, nil
}

// buildDfs puts dfs at path: a copy of the one dt built as the user, when
// DITTOFS_E2E_BIN names it, so root never runs go build, or else one built
// here.
func buildDfs(path string) error {
	src, ok, err := framework.Prebuilt("dfs")
	if err != nil {
		return err
	}
	if !ok {
		if out, err := exec.Command("go", "build", "-o", path, "github.com/cubbit/dittofs/cmd/dfs").CombinedOutput(); err != nil {
			return fmt.Errorf("go build dfs: %w\n%s", err, out)
		}
		return nil
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o755)
}

// Binary is the dfs Run built, for a test that runs a dfs command of its
// own against a configuration the running server's does not hold; it fails
// t when none was built.
func Binary(t *testing.T) string {
	t.Helper()
	if binPath == "" {
		t.Fatal("no dfs binary: the package's TestMain must call helpers.Run")
	}
	return binPath
}

// Start returns the server Run started, as it runs now, failing t when
// there is none.
func Start(t *testing.T) Server {
	t.Helper()
	if served == nil {
		t.Fatal("no server: the package's TestMain must call helpers.Run")
	}
	p := served.Placeholders()
	nfs, _ := strconv.Atoi(p["nfs-port"])
	return Server{Addr: p["server"], NFSPort: nfs, API: served.Client(), Metrics: served.Metrics()}
}

// Restart stops the server cleanly and starts it again over what it kept,
// signed in again. Its NFS adapter binds the port it bound before, so a
// mount made before the restart reaches the server again once it serves.
// When either step fails, its error carries the server's log, as Run's does
// for the first start.
func Restart(ctx context.Context) error {
	if served == nil {
		return errors.New("no server: the package's TestMain must call helpers.Run")
	}
	err := served.Halt()
	if err != nil {
		err = fmt.Errorf("stopping the server: %w", err)
	} else if err = served.Restart(ctx); err != nil {
		err = fmt.Errorf("starting the server again: %w", err)
	}
	if err != nil {
		log, _ := os.ReadFile(serverLog)
		return fmt.Errorf("%w; its log:\n%s", err, log)
	}
	return nil
}

// call is a context for one API call, which a test's cleanup makes too,
// after the test's own context ended.
func call() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Minute)
}

// Keytab is the keytab a test set as the server's, whose tag Replace
// moves on.
type Keytab struct{ etag string }

// SetKeytab sets keytab as the server's keytab, which identity accepts
// Kerberos tickets with, waits until the node applied it, and deletes the
// test's keytab again when the test ends.
func SetKeytab(t *testing.T, keytab []byte) *Keytab {
	t.Helper()
	k := &Keytab{}
	k.set(t, keytab)
	t.Cleanup(func() {
		ctx, cancel := call()
		defer cancel()
		if err := Start(t).API.DeleteKeytab(ctx, k.etag); !gone(err) {
			t.Errorf("deleting the server's keytab: %v", err)
		}
	})
	return k
}

// Replace rotates the server's keytab to keytab as an operator does, since
// the API refuses a set over a keytab: it deletes the keytab, sets keytab,
// and waits until the node applied it.
func (k *Keytab) Replace(t *testing.T, keytab []byte) {
	t.Helper()
	ctx, cancel := call()
	defer cancel()
	if err := Start(t).API.DeleteKeytab(ctx, k.etag); err != nil {
		t.Fatalf("deleting the server's keytab to replace it: %v", err)
	}
	k.set(t, keytab)
}

// keytabSetting is the installation's setting naming the keytab's secret,
// which a set writes.
const keytabSetting = "identity.keytab"

// set sets keytab where no keytab is set, keeps its tag, and waits until
// every node reporting the keytab's setting applied it.
func (k *Keytab) set(t *testing.T, keytab []byte) {
	t.Helper()
	c := Start(t).API
	ctx, cancel := call()
	defer cancel()
	_, etag, err := c.SetKeytab(ctx, keytab, "*")
	if err != nil {
		t.Fatalf("setting the server's keytab: %v", err)
	}
	k.etag = etag
	for {
		st, err := c.Settings(client.ScopeInstallation, "").Get(ctx, keytabSetting)
		if a := st.Status.Applied; err == nil && a != nil && a.Of > 0 && a.Nodes == a.Of {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the server's keytab was not applied (status %+v, %v): %v", st.Status, err, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}
