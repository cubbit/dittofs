//go:build unix

package commands

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/install"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kvstore"
)

// initEmpty is the start option the tests below give.
const initEmpty = "--initialise-if-empty"

// startWith runs dfs start over the bootstrap at config with args after it,
// as startChild does, but with its standard output apart from its log: the
// generated password goes to the one, and must never reach the other. The
// buffer is complete once the log reader returns EOF.
func startWith(
	t *testing.T,
	config string,
	args []string,
	env ...string,
) (*exec.Cmd, *bytes.Buffer, io.Reader) {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestStartChild$")
	host := slices.DeleteFunc(
		os.Environ(),
		func(kv string) bool { return strings.HasPrefix(kv, "DITTOFS_") },
	)
	cmd.Env = append(
		host,
		childEnv+"="+strings.Join(append([]string{"start", "--config", config}, args...), "\n"),
		"XDG_STATE_HOME="+t.TempDir(),
		"XDG_RUNTIME_DIR="+runtimeDir(t),
		"DITTOFS_ENCRYPTION_PASSPHRASE="+storagePassphrase,
	)
	cmd.Env = append(cmd.Env, env...)

	var stdout bytes.Buffer

	r, w := io.Pipe()

	cmd.Stdout, cmd.Stderr = &stdout, w

	if err := cmd.Start(); err != nil {
		t.Fatalf("start the child: %v", err)
	}
	go func() { _ = w.CloseWithError(cmd.Wait()) }()

	backstop := time.AfterFunc(childBound, func() { _ = cmd.Process.Kill() })

	t.Cleanup(func() {
		backstop.Stop()

		_ = cmd.Process.Kill()
	})

	return cmd, &stdout, r
}

// runWith runs dfs start with args to its end: its exit code, its standard
// output and its log.
func runWith(t *testing.T, config string, args ...string) (int, string, string) {
	t.Helper()
	cmd, stdout, log := startWith(t, config, args)
	b, _ := io.ReadAll(log)

	return cmd.ProcessState.ExitCode(), stdout.String(), string(b)
}

// refusedWith runs dfs start with args as runWith does, but ends the child
// as soon as its log shows the node listening: a start the test expects
// refused that serves instead fails at once, not at the child's time limit.
func refusedWith(t *testing.T, config string, args ...string) (int, string, string) {
	t.Helper()

	cmd, stdout, out := startWith(t, config, args)
	lines := bufio.NewScanner(out)

	var log strings.Builder
	for lines.Scan() {
		log.WriteString(lines.Text() + "\n")

		if apiAddr.MatchString(lines.Text()) {
			_ = cmd.Process.Kill()
			_, _ = io.Copy(io.Discard, out)

			break
		}
	}

	return cmd.ProcessState.ExitCode(), stdout.String(), log.String()
}

// readyWith runs dfs start with args until it answers ready and leaves it
// running; it returns the child, its standard output, the rest of its log and
// the log read so far. Readiness is polled as serveUntilSIGTERM polls it: a
// served node raises no event a test can wait on.
func readyWith(
	t *testing.T,
	config string,
	args []string,
	env ...string,
) (*exec.Cmd, *bytes.Buffer, io.Reader, *strings.Builder) {
	t.Helper()
	cmd, stdout, out := startWith(t, config, args, env...)
	lines := bufio.NewScanner(out)

	var log strings.Builder

	addr := ""
	for addr == "" && lines.Scan() {
		log.WriteString(lines.Text() + "\n")

		if m := apiAddr.FindStringSubmatch(lines.Text()); m != nil {
			addr = m[1]
		}
	}

	if addr == "" {
		t.Fatalf(
			"dfs start %v logged no API address before it ended (%v):\n%s%s",
			args,
			lines.Err(),
			log.String(),
			stdout.String(),
		)
	}

	for readiness(t, addr) != "ready" {
		time.Sleep(10 * time.Millisecond)
	}

	return cmd, stdout, out, &log
}

// serveWith runs dfs start with args until it answers ready, then stops it
// with SIGTERM, failing the test unless it exits zero; it returns the
// standard output and the log.
func serveWith(t *testing.T, config string, args []string, env ...string) (string, string) {
	t.Helper()
	cmd, stdout, out, log := readyWith(t, config, args, env...)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}

	tail, _ := io.ReadAll(out)
	log.Write(tail)

	if code := cmd.ProcessState.ExitCode(); code != 0 || !strings.Contains(log.String(), stopping) {
		t.Fatalf(
			"dfs start %v on SIGTERM: exit %d, want 0 after logging %q:\n%s",
			args,
			code,
			stopping,
			log.String(),
		)
	}

	return stdout.String(), log.String()
}

// emptyStorage is a bootstrap over storage holding nothing, under dir: no
// store directory, the journal directories devs made empty, and a key file
// path whose directory exists but whose file does not. It returns the
// bootstrap's path and the key file's.
func emptyStorage(t *testing.T, dir string, devs ...string) (string, string) {
	t.Helper()

	for _, dev := range devs {
		if err := os.Mkdir(dev, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	key := filepath.Join(dir, "keys", "storage.key")
	if err := os.Mkdir(filepath.Dir(key), 0o700); err != nil {
		t.Fatal(err)
	}

	return withJournals(
		t,
		dir,
		bootstrapFile{store: filepath.Join(dir, "store"), node: nodeUUID, key: key},
		devs...), key
}

// withJournals writes b under dir naming the journal directories devs, in
// order, and returns its path.
func withJournals(t *testing.T, dir string, b bootstrapFile, devs ...string) string {
	t.Helper()

	b.journal = ""
	config := b.write(t, dir)

	var body strings.Builder
	body.WriteString("journals:\n")

	for _, dev := range devs {
		body.WriteString("  - path: '" + dev + "'\n")
	}

	f, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteString(body.String()); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	return config
}

// readInstallation opens the store at dir after the child stopped and
// returns its installation and whether an account named admin exists.
func readInstallation(t *testing.T, dir string) (entity.Installation, bool) {
	t.Helper()

	db, err := badgerkv.Open(badgerkv.Options{Dir: dir, NodeID: testNode})
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}

	defer func() {
		if err := db.Close(); err != nil {
			t.Fatalf("close the store: %v", err)
		}
	}()

	st, err := kvstore.Open(t.Context(), db)
	if err != nil {
		t.Fatalf("open the store's records: %v", err)
	}

	in, err := st.Installation(t.Context())
	if err != nil {
		t.Fatalf("read the installation: %v", err)
	}

	_, found, err := st.ControlPlane().UserNamed(t.Context(), install.AdminName)
	if err != nil {
		t.Fatalf("read the administrator: %v", err)
	}

	return in, found
}

// snapshot returns every file under dir with its bytes, so a test can see
// that a refusal left the directory as it was.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()

	files := map[string]string{}

	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		b, err := os.ReadFile(path)
		files[path] = string(b)

		return err
	})
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}

	return files
}

// noFile fails t unless path does not exist.
func noFile(t *testing.T, what, path string) {
	t.Helper()

	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s %s after the run: stat %v, want it never created", what, path, err)
	}
}

// generatedHeader starts the line install prints before a generated password.
const generatedHeader = `The administrator "admin"'s generated password, shown once`

// With the option, dfs start over empty storage, the passphrase set and no
// key file, creates the installation and serves it: the store holds the
// signing key and the account admin, the journal directory a journal and the
// node's identity, the key file exists, and the generated password is on the
// standard output once and never in the log.
func TestStartInitialisesEmptyStorage(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)
	dev := filepath.Join(dir, "device")
	config, key := emptyStorage(t, dir, dev)

	stdout, log := serveWith(t, config, []string{initEmpty})

	if n := strings.Count(stdout, generatedHeader); n != 1 {
		t.Fatalf("standard output holds the generated password %d times, want once:\n%s", n, stdout)
	}

	_, after, _ := strings.Cut(stdout, generatedHeader)

	lines := strings.Split(after, "\n")
	if len(lines) < 2 || lines[1] == "" {
		t.Fatalf("no password on the line after the notice:\n%s", stdout)
	}

	if pw := lines[1]; strings.Contains(log, pw) {
		t.Errorf(
			"the log holds the generated password %q, want it only on the standard output:\n%s",
			pw,
			log,
		)
	}

	in, admin := readInstallation(t, filepath.Join(dir, "store"))
	if in.SigningKey == (entity.SecretRef{}) || !admin {
		t.Errorf(
			"store after the start: signing key set %v, account admin %v; want both",
			in.SigningKey != (entity.SecretRef{}),
			admin,
		)
	}

	ents, err := os.ReadDir(dev)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}

	if !slices.Contains(names, "format") || !slices.Contains(names, "node-id") {
		t.Errorf(
			"journal directory after the start: %v, want a journal (format) and the node's "+
				"identity "+
				"(node-id)",
			names,
		)
	}

	if _, err := os.Stat(key); err != nil {
		t.Errorf("key file %s after the start: %v, want it created", key, err)
	}
}

// With the option and --admin-password-env, dfs start reads the password from
// the variable, which its bootstrap scan of DITTOFS_ names does not see, and
// prints none.
func TestStartInitialisesWithThePasswordEnv(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)
	config, _ := emptyStorage(t, dir, filepath.Join(dir, "device"))

	stdout, _ := serveWith(t, config, []string{initEmpty, "--admin-password-env", "DITTOFS_T61_PW"},
		"DITTOFS_T61_PW=a-first-password")

	if strings.Contains(stdout, "generated password") {
		t.Errorf(
			"standard output prints a generated password, want none with --admin-password-env:\n%s",
			stdout,
		)
	}

	if _, admin := readInstallation(t, filepath.Join(dir, "store")); !admin {
		t.Error("store after the start: no account admin, want it created")
	}
}

// With the option and --admin-password-file, dfs start reads the password
// from the file and prints none: the flag reaches the initialisation, not
// only its checks.
func TestStartInitialisesWithThePasswordFile(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)
	config, _ := emptyStorage(t, dir, filepath.Join(dir, "device"))

	pw := filepath.Join(dir, "admin-password")
	if err := os.WriteFile(pw, []byte("a-first-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, _ := serveWith(t, config, []string{initEmpty, "--admin-password-file", pw})

	if strings.Contains(stdout, "generated password") {
		t.Errorf(
			"standard output prints a generated password, "+
				"want none with --admin-password-file:\n%s",
			stdout,
		)
	}

	if _, admin := readInstallation(t, filepath.Join(dir, "store")); !admin {
		t.Error("store after the start: no account admin, want it created")
	}
}

// With the option, dfs start over an installation it would start anyway
// serves it and initialises nothing: no signing key, no account, nothing
// printed.
func TestStartInitialisesNothingOverAnInstallation(t *testing.T) {
	dir := t.TempDir()
	config := installed(t, dir)

	stdout, _ := serveWith(t, config, []string{initEmpty})

	if stdout != "" {
		t.Errorf("standard output %q, want nothing printed", stdout)
	}

	in, admin := readInstallation(t, filepath.Join(dir, "store"))
	if in.SigningKey != (entity.SecretRef{}) || admin {
		t.Errorf(
			"store after the start: signing key set %v, account admin %v; want neither",
			in.SigningKey != (entity.SecretRef{}),
			admin,
		)
	}
}

// firstError is the first line of out that starts with "Error: ".
func firstError(out string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "Error: ") {
			return line
		}
	}

	return ""
}

// With the option, dfs start over a store that an interrupted init left
// initialised, its journal directory empty, answers as it does without the
// option, a node refused at start for a journal it does not hold, and
// leaves the journal directory empty and the signing key unset.
func TestStartWithTheOptionLeavesAHalfInstallation(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	store, dev := filepath.Join(dir, "store"), filepath.Join(dir, "device")
	if err := os.Mkdir(dev, 0o700); err != nil {
		t.Fatal(err)
	}

	db, err := badgerkv.Open(badgerkv.Options{Dir: store, NodeID: testNode})
	if err != nil {
		t.Fatal(err)
	}

	initErr := kvstore.Init(t.Context(), db, [16]byte{'h', 'a', 'l', 'f'})
	if err := errors.Join(initErr, db.Close()); err != nil {
		t.Fatal(err)
	}

	config := bootstrapFile{
		store:   store,
		journal: dev,
		node:    nodeUUID,
		key:     storageKeyFile(t, dir),
	}.write(
		t,
		dir,
	)

	// Pinned before the option existed: the check passes on the store, and
	// the node refuses at start the journal directory that holds none.
	const want = "Error: starting the node: node: start step engine:"

	code, _, log := runWith(t, config)
	if code != 1 || !strings.HasPrefix(firstError(log), want) {
		t.Fatalf(
			"dfs start without the option: exit %d, first error %q; want 1 and %q",
			code,
			firstError(log),
			want,
		)
	}

	gotCode, stdout, gotLog := runWith(t, config, initEmpty)
	if gotCode != code || firstError(gotLog) != firstError(log) || stdout != "" {
		t.Errorf(
			"dfs start with the option: exit %d, first error %q, output %q; want exit %d, %q and "+
				"nothing printed, as without it",
			gotCode,
			firstError(gotLog),
			stdout,
			code,
			firstError(log),
		)
	}

	if ents, err := os.ReadDir(dev); err != nil || len(ents) != 0 {
		t.Errorf(
			"journal directory after the run: %d entries (%v), want it still empty",
			len(ents),
			err,
		)
	}

	if in, _ := readInstallation(t, store); in.SigningKey != (entity.SecretRef{}) {
		t.Error("store after the run: signing key set, want the half installation left as it was")
	}
}

// With the option, a store that gains an installation after the start's check,
// as an interrupted dfs init leaves one, is refused and not finished: the
// start exits non-zero naming the store, leaves the installation's signing
// key unset, creates no administrator, prints no password and writes nothing
// to the journal directory.
func TestStartWithTheOptionRefusesAStoreThatGainedAnInstallation(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	dev := filepath.Join(dir, "device")
	config, key := emptyStorage(t, dir, dev)
	store := filepath.Join(dir, "store")

	// The key file exists, so a start that finished the installation would
	// open it and serve, not stop on a missing key.
	if _, err := keyprovider.CreateKeyFile(key, storagePassphrase); err != nil {
		t.Fatal(err)
	}

	cmd, stdout, out := startWith(t, config, []string{initEmpty}, plantEnv+"="+store)
	log, _ := io.ReadAll(out)

	if code := cmd.ProcessState.ExitCode(); code != 1 {
		t.Errorf("exit %d, want 1:\n%s", code, log)
	}

	if want := install.ErrNotEmpty.Error(); !strings.Contains(firstError(string(log)), want) {
		t.Errorf("first error %q, want it to say %q", firstError(string(log)), want)
	}

	if stdout.Len() != 0 {
		t.Errorf("standard output %q, want nothing printed", stdout.String())
	}

	in, admin := readInstallation(t, store)
	if in.SigningKey != (entity.SecretRef{}) || admin {
		t.Errorf(
			"store after the start: signing key set %v, account admin %v; want neither",
			in.SigningKey != (entity.SecretRef{}),
			admin,
		)
	}

	if ents, err := os.ReadDir(dev); err != nil || len(ents) != 0 {
		t.Errorf("journal directory after the run: %d entries (%v), want it empty", len(ents), err)
	}
}

// With the option, dfs start over a journal and no store refuses as it does
// without it, the store lost, and creates no store and no key file, leaving
// the journal's bytes as they were.
func TestStartWithTheOptionRefusesALostStore(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)
	dev := filepath.Join(dir, "device")

	config, key := emptyStorage(t, dir, dev)

	other := [16]byte{'l', 'o', 's', 't'}
	if _, err := journal.Init(t.Context(), dev, other, journaltest.SuitableMount()); err != nil {
		t.Fatalf("journal init: %v", err)
	}

	before := snapshot(t, dev)

	code, stdout, log := runWith(t, config, initEmpty)

	if code == 0 || !strings.Contains(log, "Error: the start check: the metadata store is lost") ||
		stdout != "" {
		t.Errorf(
			"dfs start with the option over a lost store: exit %d, output %q, log:\n%s\nwant "+
				"non-zero "+
				"naming the lost store, nothing printed",
			code,
			stdout,
			log,
		)
	}

	noFile(t, "store directory", filepath.Join(dir, "store"))
	noFile(t, "key file", key)

	if after := snapshot(t, dev); !maps(before, after) {
		t.Errorf(
			"journal directory changed by the refusal: %d files before, %d after",
			len(before),
			len(after),
		)
	}
}

// maps reports whether a and b hold the same files with the same bytes.
func maps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}

	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}

	return true
}

// With the option, dfs start over no store and journal directories of which
// one is not empty, or missing, refuses as it does without the option, not
// initialised, and creates no store and no key file: the option initialises
// only directories that all exist and are empty, which the start check alone
// does not tell apart from these.
func TestStartWithTheOptionNeedsEveryJournalDirectoryEmpty(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, second string)
	}{
		{"a stray file in the second", func(t *testing.T, second string) {
			if err := os.WriteFile(filepath.Join(second, "stray"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"the second missing", func(t *testing.T, second string) {
			if err := os.Remove(second); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			skipUnsuitableMount(t, dir)
			first, second := filepath.Join(dir, "device1"), filepath.Join(dir, "device2")
			config, key := emptyStorage(t, dir, first, second)
			tc.prepare(t, second)

			code, stdout, log := runWith(t, config, initEmpty)

			if code == 0 ||
				!strings.Contains(log, "Error: the start check: the node is not initialised") ||
				stdout != "" {
				t.Errorf(
					"dfs start with the option (%s): exit %d, output %q, log:\n%s\nwant "+
						"non-zero, not "+
						"initialised, nothing printed",
					tc.name,
					code,
					stdout,
					log,
				)
			}

			noFile(t, "store directory", filepath.Join(dir, "store"))
			noFile(t, "key file", key)

			if ents, err := os.ReadDir(first); err != nil || len(ents) != 0 {
				t.Errorf(
					"first journal directory after the refusal: %d entries (%v), want it "+
						"still empty",
					len(ents),
					err,
				)
			}
		})
	}
}

// With the option, dfs start over a store directory it cannot identify, a
// stray file and no store in it, and empty journal directories refuses as it
// does without the option, and leaves the store's bytes as they were and no
// key file: the option acts on "not initialised" alone, never on another
// refusal.
func TestStartWithTheOptionRefusesAnUnidentifiedStore(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)
	config, key := emptyStorage(t, dir, filepath.Join(dir, "device"))

	store := filepath.Join(dir, "store")
	if err := os.Mkdir(store, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(store, "stray"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	before := snapshot(t, store)

	code, stdout, log := refusedWith(t, config, initEmpty)

	if code == 0 ||
		!strings.Contains(log, "Error: the start check: the node's storage cannot be identified") ||
		stdout != "" {
		t.Errorf(
			"dfs start with the option over an unidentified store: exit %d, output %q, "+
				"log:\n%s\nwant "+
				"non-zero, cannot be identified, nothing printed",
			code,
			stdout,
			log,
		)
	}

	if after := snapshot(t, store); !maps(before, after) {
		t.Errorf(
			"store directory changed by the refusal: %d files before, %d after",
			len(before),
			len(after),
		)
	}

	noFile(t, "key file", key)
}

// The password flags of dfs start belong to the option: without it each is
// refused naming the option, creating nothing; with it, a flag given an empty
// value is refused naming the flag, rather than read as no flag, which would
// generate a password. Each runs in a child: a start that let a flag pass
// would serve, and the child's time limit ends it where the test's own
// process would wait for the test timeout.
func TestStartPasswordFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{
			"file without the option",
			[]string{"--admin-password-file", "pw"},
			[]string{"--admin-password-file", initEmpty},
		},
		{
			"env without the option",
			[]string{"--admin-password-env", "PW"},
			[]string{"--admin-password-env", initEmpty},
		},
		{
			"empty file",
			[]string{initEmpty, "--admin-password-file", ""},
			[]string{install.ErrPassword.Error(), "--admin-password-file"},
		},
		{
			"empty env",
			[]string{initEmpty, "--admin-password-env", ""},
			[]string{install.ErrPassword.Error(), "--admin-password-env"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			config, key := emptyStorage(t, dir, filepath.Join(dir, "device"))
			code, out, log := runWith(t, config, tc.args...)

			got := firstError(log)
			if code != 1 || out != "" || !containsAll(got, tc.want) {
				t.Errorf(
					"dfs start %v: exit %d, output %q, first error %q; want exit 1 naming "+
						"%q, nothing printed",
					tc.args,
					code,
					out,
					got,
					tc.want,
				)
			}

			noFile(t, "store directory", filepath.Join(dir, "store"))
			noFile(t, "key file", key)
		})
	}
}

// containsAll reports whether s holds every one of subs.
func containsAll(s string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}

	return true
}

// The option is given on the command line only, and is off by default: the
// bootstrap refuses it as a key and as a DITTOFS_ name.
func TestStartOptionIsCommandLineOnly(t *testing.T) {
	flag := newStartCmd().Flags().Lookup(strings.TrimPrefix(initEmpty, "--"))
	if flag == nil || flag.DefValue != "false" {
		t.Fatalf("dfs start's %s: %v, want a flag off by default", initEmpty, flag)
	}

	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	config, _ := emptyStorage(t, dir, filepath.Join(dir, "device"))

	f, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteString("initialise_if_empty: true\n"); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := runDfs("start", "--config", config); err == nil ||
		!strings.Contains(err.Error(), "initialise_if_empty") ||
		!strings.Contains(err.Error(), "unknown key") {
		t.Errorf(
			"dfs start with initialise_if_empty in the bootstrap: %v, want it refused as an "+
				"unknown key",
			err,
		)
	}

	dir = t.TempDir()
	config, _ = emptyStorage(t, dir, filepath.Join(dir, "device"))
	t.Setenv("DITTOFS_INITIALISE_IF_EMPTY", "1")

	if _, err := runDfs("start", "--config", config); err == nil ||
		!strings.Contains(err.Error(), "DITTOFS_INITIALISE_IF_EMPTY") ||
		!strings.Contains(err.Error(), "unknown name") {
		t.Errorf(
			"dfs start with DITTOFS_INITIALISE_IF_EMPTY set: %v, want it refused as an "+
				"unknown name",
			err,
		)
	}
}
