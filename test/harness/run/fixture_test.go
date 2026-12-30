package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/test/harness/registry"
	"github.com/cubbit/dittofs/test/harness/report"
)

// fakeServer is a started fixture that gives fixed placeholders, and
// {mount} when mount is set. Each reset says which share in the cell's
// output.
type fakeServer struct {
	stops      int
	resets     int
	err        error // what Stop reports
	resetErr   error // what Reset reports
	mount      string
	client     []string  // what Command puts before a command, as a client would
	clientRoot bool      // the root flag Command was last called with
	out        io.Writer // the cell's output
}

func (f *fakeServer) Placeholders() map[string]string {
	// Each reset moves {smb-port}, as a restart moves a port.
	vals := map[string]string{"server": "10.0.0.9", "nfs-port": "40001", "smb-port": strconv.Itoa(40002 + f.resets), "share": "one", "user": "dt-user", "user2": "dt-user2", "password": "s3cret"}
	if f.mount != "" {
		vals["mount"] = f.mount
	}
	return vals
}

func (f *fakeServer) Reset(_ context.Context, share string) error {
	f.resets++
	_, _ = fmt.Fprintln(f.out, "[dt] fake reset", share)
	return f.resetErr
}

func (f *fakeServer) Command(argv []string, _ string, _ []string, root bool) ([]string, error) {
	f.clientRoot = root
	return append(slices.Clone(f.client), argv...), nil
}

func (f *fakeServer) Stop() error {
	f.stops++
	return f.err
}

// asked is a fixture a start was asked for, with the services'
// variables it was given.
type asked struct {
	registry.Fixture
	services []string
}

// fakeFixture is a fixture start that calls start, and the fixtures it was
// asked for, from cells that may run at once.
func fakeFixture(t *testing.T, start func(ctx context.Context) (fixtureServer, error)) (startFunc, *[]asked) {
	t.Helper()
	var list []asked
	var mu sync.Mutex
	return func(ctx context.Context, f registry.Fixture, services []string, bin, out string, w io.Writer) (fixtureServer, error) {
		mu.Lock()
		list = append(list, asked{f, services})
		mu.Unlock()
		s, err := start(ctx)
		if fake, ok := s.(*fakeServer); ok {
			fake.out = w
		}
		return s, err
	}, &list
}

const fixtureSuite = `suites:
  f:
    cmd: ["echo {server}:{nfs-port} {user}", "test {password} = s3cret", "grep -qx pw=s3cret {out}/config/a.conf"]
    templates: "t/*.template"
    matrix: { p: [memory, badger-s3, badger-gcs] }
    fixture: { profile: "{p}", nfs: export, lease: 30s }
`

// A cell with a fixture has {bin} built, its server started with the cell's
// values before its first test, its placeholders filled, and its server
// stopped after its last test; {password} never reaches the log, and is in
// a template's file only while the cell runs. An S3
// profile's fixture is given the variables of the S3 service it needs. A
// cell whose fixture dt can't set up yet doesn't run, and starts nothing.
func TestFixtureCell(t *testing.T) {
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // what the need's check asks
		_, _ = io.WriteString(w, `{"services": {"s3": "running", "kms": "running"}}`)
	}))
	t.Cleanup(s3.Close)
	t.Setenv("LOCALSTACK_ENDPOINT", s3.URL)
	server := &fakeServer{}
	start, asked := fakeFixture(t, func(context.Context) (fixtureServer, error) { return server, nil })
	root, r := repo(t, fixtureSuite, withBins(map[string]string{"go.mod": goModule["go.mod"], "t/a.conf.template": "pw={password}\n"}))
	rep, out := runTarget(t, root, r, "f", false, start)
	if len(rep.Outcomes) != 3 || rep.Outcomes[0].Result != report.Passed || rep.Outcomes[1].Result != report.Passed {
		t.Fatalf("outcomes %+v\n%s", rep.Outcomes, out)
	}
	if o := rep.Outcomes[2]; o.Result != report.NotRun || o.Note != `dt doesn't set up the "badger-gcs" profile yet` {
		t.Errorf("badger-gcs: %+v", o)
	}
	a := *asked
	if len(a) != 2 || a[0].Profile != "memory" || a[0].Lease != "30s" || a[1].Profile != "badger-s3" || server.stops != 2 || server.resets != 0 {
		t.Errorf("fixtures asked for %+v, stopped %d times, reset %d times", a, server.stops, server.resets)
	}
	if len(a) == 2 && !slices.Contains(a[1].services, "LOCALSTACK_ENDPOINT="+s3.URL) {
		t.Errorf("badger-s3's fixture was given %q", a[1].services)
	}
	for _, bin := range []string{"dfs", "dfsctl"} {
		if _, err := os.Stat(filepath.Join(rep.Dir, "bin", bin)); err != nil {
			t.Errorf("{bin}: %v", err)
		}
	}
	log, _ := os.ReadFile(filepath.Join(rep.Dir, "logs", "f-memory.log"))
	if !strings.Contains(out, "[dt] $ echo 10.0.0.9:40001 dt-user\n") || strings.Contains(string(log), "s3cret") {
		t.Errorf("the command as shown:\n%s\nlog:\n%s", out, log)
	}
	if got, want := readFile(t, filepath.Join(rep.Dir, "f-memory", "config", "a.conf")), "pw={password}\n"; got != want {
		t.Errorf("a.conf after the cell: %q, want %q", got, want)
	}
}

// A fixture with Kerberos has its KDC's image built from the checkout, one of
// the fixture's own steps, before its server starts, and gives {realm} and
// {krb5-conf}.
func TestFixtureKerberosImage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("dt sets up Kerberos only on Linux")
	}
	log := fakeDocker(t)
	var before string // the docker calls when the fixture started
	start, _ := fakeFixture(t, func(context.Context) (fixtureServer, error) {
		data, _ := os.ReadFile(log)
		before = string(data)
		return &fakeServer{}, nil
	})
	root, r := repo(t, `suites:
  k: { cmd: "echo {realm} {krb5-conf}", fixture: { profile: memory, smb: true, kerberos: true } }
`, withBins(map[string]string{"go.mod": goModule["go.mod"]}))
	rep, out := runTarget(t, root, r, "k", false, start)
	build := "build\n-q\n-t\ndittofs-dt-kdc\n" + filepath.Join("test", "smb-conformance", "kdc") + "\n"
	if o := rep.Outcomes[0]; o.Result != report.Passed || !strings.Contains(before, build) {
		t.Errorf("outcome %+v, docker calls before the fixture:\n%s\n%s", o, before, out)
	}
}

// A fixture that fails its setup leaves its cell not run and its tests
// unstarted; one that passes the setup's limit is tried once.
func TestFixtureSetupFails(t *testing.T) {
	start, _ := fakeFixture(t, func(context.Context) (fixtureServer, error) {
		return nil, errors.New("dfs exited before its API answered")
	})
	root, r := repo(t, fixtureSuite, withBins(map[string]string{"go.mod": goModule["go.mod"], "t/a.conf.template": "pw={password}\n"}))
	rep, out := runTarget(t, root, r, "f/memory", false, start)
	if o := rep.Outcomes[0]; o.Result != report.NotRun || o.Note != "the fixture: dfs exited before its API answered" || strings.Contains(out, "[dt] $ echo") {
		t.Errorf("a failed setup: %+v\n%s", o, out)
	}

	// Long enough for the build, which the first run cached.
	fixtureSetup = 3 * time.Second
	t.Cleanup(func() { fixtureSetup = 5 * time.Minute })
	// The stalled step's own error stays in the note, naming what it waited on.
	start, asked := fakeFixture(t, func(ctx context.Context) (fixtureServer, error) {
		<-ctx.Done()
		return nil, fmt.Errorf("the journal never held its 16 spares (last 4): %w", ctx.Err())
	})
	rep, _ = runTarget(t, root, r, "f/memory", false, start)
	const stalled = "the fixture wasn't set up within 3s, and isn't retried; " +
		"the fixture: the journal never held its 16 spares (last 4): context deadline exceeded"
	if o := rep.Outcomes[0]; o.Result != report.NotRun || o.Note != stalled || len(*asked) != 1 {
		t.Errorf("a setup past its limit: note %q, want %q; result %s, started %d times", o.Note, stalled, o.Result, len(*asked))
	}
}

// A server that ended before its cell did fails the cell, whatever its tests
// say.
func TestFixtureServerEnds(t *testing.T) {
	server := &fakeServer{err: errors.New("dfs exited before its cell ended: exit status 2")}
	start, _ := fakeFixture(t, func(context.Context) (fixtureServer, error) { return server, nil })
	root, r := repo(t, fixtureSuite, withBins(map[string]string{"go.mod": goModule["go.mod"], "t/a.conf.template": "pw={password}\n"}))
	rep, _ := runTarget(t, root, r, "f/memory", false, start)
	if o := rep.Outcomes[0]; o.Result != report.Failed || o.Note != "the fixture: dfs exited before its cell ended: exit status 2" {
		t.Errorf("outcome %+v", o)
	}
}

// The fixture's own steps share one limit: an image pulled after the server
// started has only what the start left of it, not a limit of its own. A start
// that uses up the limit leaves the pull nothing, so docker never runs; a pull
// with a limit of its own would run it. The fixture is knfsd's, which builds
// no dfs, so the start and the pull are the only steps under the limit.
func TestFixtureStepsShareTheLimit(t *testing.T) {
	fixtureSetup = time.Second // long enough for a pull with a limit of its own to start
	t.Cleanup(func() { fixtureSetup = 5 * time.Minute })
	start, asked := fakeFixture(t, func(ctx context.Context) (fixtureServer, error) {
		<-ctx.Done() // a start that ends as the limit does
		return &fakeServer{}, nil
	})
	root, r := repo(t, `suites:
  f: { image: x, cmd: "true", fixture: { server: knfsd, nfs: export } }
`, nil)
	log := fakeDocker(t)
	t.Setenv("FAKE_IMAGE", "stall")
	cells, err := Select(root, r, "f", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cells[0].Needs = nil // the test's, not this machine's knfsd
	var out bytes.Buffer
	rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out, start: start})
	if err != nil {
		t.Fatal(err)
	}
	const spent = "the fixture wasn't set up within 1s, and isn't retried; the image: context deadline exceeded"
	if o := rep.Outcomes[0]; o.Result != report.NotRun || o.Note != spent || len(*asked) != 1 || !strings.Contains(out.String(), "[dt] $ docker pull x\n") {
		t.Errorf("note %q, want %q; result %s, started %d times\n%s", o.Note, spent, o.Result, len(*asked), out.String())
	}
	if data, err := os.ReadFile(log); err == nil {
		t.Errorf("docker ran after the start used up the limit:\n%s", data)
	}
}

// A fixture with reset: each has the share of each test of its cell reset
// before the test, and a test whose reset fails doesn't run. A test's {share}
// is its share= in a .txt list, else the fixture's first share. The fixture
// finds its shares file from the repository's root, and the commands get
// {smb-port}, read again for each test, and {user2}.
func TestFixtureResetEach(t *testing.T) {
	server := &fakeServer{}
	start, asked := fakeFixture(t, func(context.Context) (fixtureServer, error) { return server, nil })
	root, r := repo(t, `suites:
  r:
    cmd: "echo {test} {share} {smb-port} {user2}"
    tests: list.txt
    fixture: { profile: memory, smb: true, shares: smb/shares.yaml, reset: each }
`, withBins(map[string]string{"go.mod": goModule["go.mod"], "smb/shares.yaml": "- name: /one\n- name: /two\n", "list.txt": "a share=two\nb\n"}))
	rep, out := runTarget(t, root, r, "r", false, start)
	var steps []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "[dt] fake reset") || strings.HasPrefix(line, "[dt] $ echo") {
			steps = append(steps, line)
		}
	}
	want := []string{"[dt] fake reset two", "[dt] $ echo a two 40003 dt-user2", "[dt] fake reset one", "[dt] $ echo b one 40004 dt-user2"}
	if o := rep.Outcomes[0]; o.Result != report.Passed || !slices.Equal(steps, want) {
		t.Errorf("outcome %+v, steps:\n%s\nwant:\n%s", o, strings.Join(steps, "\n"), strings.Join(want, "\n"))
	}
	if a := *asked; a[0].Shares != filepath.Join(root, "smb", "shares.yaml") {
		t.Errorf("the fixture's shares file: %s", a[0].Shares)
	}

	server.resetErr = errors.New("the API answered 500")
	rep, out = runTarget(t, root, r, "r", false, start)
	if o := rep.Outcomes[0]; o.Result != report.NotRun || o.Note != "a: its share wasn't reset: the API answered 500; b: its share wasn't reset: the API answered 500" || strings.Contains(out, "[dt] $ echo") {
		t.Errorf("a failed reset: %+v\n%s", o, out)
	}
}

// A fixture with a client runs each command there, and dt shows it as it
// runs.
func TestCommandOnTheClient(t *testing.T) {
	start, _ := fakeFixture(t, func(context.Context) (fixtureServer, error) {
		return &fakeServer{client: []string{"env", "ON_CLIENT=yes"}}, nil
	})
	root, r := repo(t, `suites:
  c:
    cmd: { sh: 'test "$ON_CLIENT" = yes' }
    fixture: { profile: memory, nfs: export }
`, withBins(map[string]string{"go.mod": goModule["go.mod"]}))
	rep, out := runTarget(t, root, r, "c", false, start)
	if o := rep.Outcomes[0]; o.Result != report.Passed || !strings.Contains(out, "[dt] $ env ON_CLIENT=yes sh -c") {
		t.Errorf("outcome %+v\n%s", o, out)
	}
}

// A root suite's command runs as root on the fixture's client: the fixture
// is told to keep root, and dt's root wrapper carries it through sudo.
func TestRootCommandOnTheClient(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("namespaced clients are Linux's")
	}
	fakeSudo(t)
	// mount.nfs satisfies the nfs-client need the fixture implies; nsenter
	// passes through the separator so the real wrapper runs without namespaces.
	tools := t.TempDir()
	for name, body := range map[string]string{
		"mount.nfs": "#!/bin/sh\nexit 0\n",
		"nsenter":   "#!/bin/sh\nsep=0\nfor a; do if [ \"$a\" = -- ]; then sep=1; break; fi; done\n[ \"$sep\" = 1 ] || exit 2\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n",
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	server := &fakeServer{client: []string{"nsenter", "--"}}
	start, _ := fakeFixture(t, func(context.Context) (fixtureServer, error) { return server, nil })
	root, r := repo(t, `suites:
  c:
    cmd: "true"
    needs: [root]
    fixture: { profile: memory, nfs: export, client: namespace }
`, withBins(map[string]string{"go.mod": goModule["go.mod"]}))
	rep, out := runTarget(t, root, r, "c", false, start)
	if o := rep.Outcomes[0]; o.Result != report.Passed {
		t.Fatalf("outcome %+v\n%s", o, out)
	}
	if !server.clientRoot {
		t.Error("the fixture's Command was not told the suite runs as root")
	}
	line := ""
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "[dt] $ ") && strings.HasSuffix(l, "nsenter -- true") {
			line = l
		}
	}
	if line == "" || !strings.Contains(line, "sudo -n env -C ") || strings.Index(line, "sudo -n env -C ") > strings.Index(line, "nsenter -- true") {
		t.Errorf("root command not wrapped through sudo and nsenter in order:\n%s", out)
	}
}

// A real run, which passes no start of its own, leaves a cell whose fixture
// the DittoFS server can't serve yet not run, naming why, before it builds
// {bin}; Blocked, which dt list reads, says the same.
func TestUnservedFixtureNotRun(t *testing.T) {
	root, r := repo(t, `suites:
  u: { cmd: "true", fixture: { profile: memory, smb: { mount: true } } }
`, withBins(map[string]string{"go.mod": goModule["go.mod"]}))
	rep, out := runTarget(t, root, r, "u", false)
	want := "dt mounts no share over SMB yet"
	if o := rep.Outcomes[0]; o.Result != report.NotRun || !strings.HasPrefix(o.Note, want) {
		t.Errorf("outcome %+v, want not run naming %q\n%s", o, want, out)
	}
	if _, err := os.Stat(filepath.Join(rep.Dir, "bin")); err == nil {
		t.Errorf("{bin} was built for a cell that can't run")
	}
	if why, _ := Blocked(r.Suites[0], nil, func(string) error { return nil }); !strings.HasPrefix(why, want) {
		t.Errorf("Blocked: %q, want %q", why, want)
	}
}
