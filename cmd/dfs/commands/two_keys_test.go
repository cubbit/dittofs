package commands

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/install"
	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
)

// sameKey is the refusal of one wrapping key named by both roles.
const sameKey = ": keys.storage.kind: names the same key as keys.protocol"

// missingKeys is a bootstrap over empty storage under dir whose two key
// files do not exist yet, in a directory of their own that does.
func missingKeys(t *testing.T, dir string) bootstrapFile {
	t.Helper()

	dev, keys := filepath.Join(dir, "device"), filepath.Join(dir, "keys")
	for _, d := range []string{dev, keys} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	return bootstrapFile{
		store:    filepath.Join(dir, "store"),
		journal:  dev,
		node:     nodeUUID,
		key:      filepath.Join(keys, "storage.key"),
		protocol: filepath.Join(keys, "protocol.key"),
	}
}

// commandsThatInitialise are the three commands that build a node from a
// bootstrap, each run over config to its refusal, answering the error, with
// the lines below its first, and what it printed.
var commandsThatInitialise = []struct {
	name string
	run  func(t *testing.T, config string) (line, stdout string)
}{
	{"init", func(t *testing.T, config string) (string, string) {
		out, err := runDfs("init", "--config", config)
		if err == nil {
			return "", out
		}

		return "Error: " + err.Error(), out
	}},
	{"start", func(t *testing.T, config string) (string, string) {
		_, out, log := refusedWith(t, config)

		return strings.TrimSpace(log), out
	}},
	{"start " + initEmpty, func(t *testing.T, config string) (string, string) {
		_, out, log := refusedWith(t, config, initEmpty)

		return strings.TrimSpace(log), out
	}},
}

// A bootstrap that leaves out a role's wrapping key is refused by dfs init
// and by dfs start, with and without its initialise option, naming every key
// left out, before anything is created or printed (RFC 13 §7).
func TestBothKeysMustBeNamed(t *testing.T) {
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	for _, omit := range [][]string{{"protocol"}, {"storage"}, {"protocol", "storage"}} {
		for _, c := range commandsThatInitialise {
			t.Run(c.name+" without "+strings.Join(omit, " and "), func(t *testing.T) {
				dir := t.TempDir()
				skipUnsuitableMount(t, dir)

				b := missingKeys(t, dir)
				b.omit = omit
				config := b.write(t, dir)
				before := snapshot(t, dir)

				line, stdout := c.run(t, config)

				for _, role := range omit {
					want := config + ": keys." + role + ".kind: required"
					if !strings.Contains(line, want) {
						t.Errorf("dfs %s: refused with %q, want %q named", c.name, line, want)
					}
				}

				if stdout != "" {
					t.Errorf("dfs %s printed %q, want nothing", c.name, stdout)
				}

				unchanged(t, dir, before)
				noStore(t, dir)
			})
		}
	}
}

// A node installed with only the storage key is refused by dfs start, which
// names keys.protocol and changes no file of the installation.
func TestStartRefusesAnInstalledNodeWithNoProtocolKey(t *testing.T) {
	dir := t.TempDir()
	b := installation(t, dir)
	b.omit = []string{"protocol"}
	config := b.write(t, dir)
	before := snapshot(t, dir)

	code, _, log := refusedWith(t, config)

	want := "Error: " + config + ": keys.protocol.kind: required"
	if code == 0 || firstError(log) != want {
		t.Errorf("dfs start: exit %d, error %q, want non-zero and %q", code, firstError(log), want)
	}

	unchanged(t, dir, before)
}

// On a host not initialised yet, whose bootstrap names two key files that do
// not exist, dfs start says to run dfs init, which makes them, and creates
// nothing.
func TestStartOnANewHostSaysToRunInit(t *testing.T) {
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	config := missingKeys(t, dir).write(t, dir)
	before := snapshot(t, dir)

	code, _, log := refusedWith(t, config)

	if code == 0 || !strings.Contains(log, "the node is not initialised") ||
		!strings.Contains(log, "run dfs init") {
		t.Errorf(
			"dfs start on a new host: exit %d, log:\n%s\nwant a refusal saying to run dfs init",
			code,
			log,
		)
	}

	unchanged(t, dir, before)
	noStore(t, dir)
}

// An installed node whose protocol key file is gone is refused by dfs start,
// which names the missing path, creates no key file in its place and leaves
// the installation as it was.
func TestStartRefusesALostProtocolKeyFile(t *testing.T) {
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	for _, args := range [][]string{nil, {initEmpty}} {
		t.Run(strings.Join(append([]string{"start"}, args...), " "), func(t *testing.T) {
			dir := t.TempDir()
			skipUnsuitableMount(t, dir)

			b := missingKeys(t, dir)
			config := b.write(t, dir)

			if _, err := runDfs("init", "--config", config); err != nil {
				t.Fatalf("dfs init: %v", err)
			}

			if err := os.Remove(b.protocol); err != nil {
				t.Fatal(err)
			}

			code, _, log := refusedWith(t, config, args...)

			if line := firstError(log); code == 0 ||
				!strings.Contains(line, "the protocol key: ") ||
				!strings.Contains(line, b.protocol) {
				t.Errorf(
					"dfs start: exit %d, error %q, want non-zero and the protocol key at %s named",
					code,
					line,
					b.protocol,
				)
			}

			if ents, err := os.ReadDir(filepath.Dir(b.key)); err != nil || len(ents) != 1 {
				t.Errorf(
					"key directory after the refusal: %d entries, %v; want the storage key alone",
					len(ents),
					err,
				)
			}
		})
	}
}

// One wrapping key in both roles is refused by dfs init and dfs start: a copy
// of the key file under another name, and one path that names no file yet,
// which stays absent.
func TestOneKeyInBothRolesIsRefused(t *testing.T) {
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	copied := func(t *testing.T, b *bootstrapFile) {
		raw, err := os.ReadFile(roleKeyFile(t, "storage"))
		if err != nil {
			t.Fatal(err)
		}

		for _, path := range []string{b.key, b.protocol} {
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	missing := func(_ *testing.T, b *bootstrapFile) {
		b.protocol = b.key
	}

	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, b *bootstrapFile)
	}{
		{"a copied file", copied},
		{"one missing path", missing},
	} {
		for _, c := range commandsThatInitialise {
			t.Run(c.name+" over "+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				skipUnsuitableMount(t, dir)

				b := missingKeys(t, dir)
				tc.prepare(t, &b)
				config := b.write(t, dir)
				before := snapshot(t, dir)

				line, stdout := c.run(t, config)

				if !strings.HasSuffix(line, config+sameKey) || stdout != "" {
					t.Errorf("dfs %s: error %q, printed %q; want %q and nothing printed",
						c.name, line, stdout, config+sameKey)
				}

				unchanged(t, dir, before)
				noStore(t, dir)
			})
		}
	}
}

// Two paths that name one missing file through a linked directory pass the
// check made before the files exist, and are refused once the file does,
// with the store not initialised.
func TestInitRefusesOneKeyFileReachedByTwoPaths(t *testing.T) {
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	b := missingKeys(t, dir)

	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Dir(b.key), link); err != nil {
		t.Fatal(err)
	}

	b.protocol = filepath.Join(link, filepath.Base(b.key))
	config := b.write(t, dir)

	if _, err := runDfs("init", "--config", config); err == nil || err.Error() != config+sameKey {
		t.Errorf("dfs init: %v, want %q", err, config+sameKey)
	}

	db := openTestStore(t, b.store)
	if _, err := metadata.Open(t.Context(), db); !errors.Is(err, metadata.ErrNotInitialised) {
		t.Errorf("store after the refusal: open got %v, want it not initialised", err)
	}
}

// openTestStore opens the Badger store at dir, closed when the test ends.
func openTestStore(t *testing.T, dir string) kv.KV {
	t.Helper()

	db, err := badgerkv.Open(badgerkv.Options{Dir: dir, NodeID: testNode})
	if err != nil {
		t.Fatalf("open the store at %s: %v", dir, err)
	}

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})

	return db
}

// createdNotice is what init prints of the role's key file it created, with
// what losing that key loses.
func createdNotice(role, file string) string {
	lost := map[string]string{
		"storage":  "the data",
		"protocol": "every secret sealed under it",
	}[role]

	return "created the " + role + " key file " + file +
		"\nCopy it off this host now and keep its passphrase: losing either loses " +
		lost + ", and nothing recovers it."
}

// With neither key file there, dfs init creates both with mode 0600, two
// different keys the passphrase opens, prints each once with the warning to
// copy it off the host, and leaves keys ValidateKeys accepts.
func TestInitCreatesBothKeyFiles(t *testing.T) {
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	b := missingKeys(t, dir)
	config := b.write(t, dir)

	out, err := runDfs("init", "--config", config)
	if err != nil {
		t.Fatalf("dfs init: %v", err)
	}

	ids := map[string]string{}

	for role, file := range map[string]string{"storage": b.key, "protocol": b.protocol} {
		if n := strings.Count(out, createdNotice(role, file)); n != 1 {
			t.Errorf("dfs init output %q: %s key notice printed %d times, want once", out, role, n)
		}

		fi, err := os.Stat(file)
		if err != nil {
			t.Fatalf("the %s key file: %v", role, err)
		}

		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s key file mode: got %v, want 0600", role, fi.Mode().Perm())
		}

		p, err := keyprovider.NewProviderWithPassphrase(
			t.Context(),
			keyprovider.Config{Kind: keyprovider.KindLocal, File: file},
			storagePassphrase,
		)
		if err != nil {
			t.Fatalf("open the %s key file with the passphrase: %v", role, err)
		}

		ids[role] = p.CurrentMasterKeyID()

		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if ids["storage"] == ids["protocol"] {
		t.Errorf("both key files hold the key %s, want two keys", ids["storage"])
	}

	if ents, err := os.ReadDir(filepath.Dir(b.key)); err != nil || len(ents) != 2 {
		t.Errorf("key directory after init: %d entries, %v; want the two key files", len(ents), err)
	}

	cfg, err := bootstrap.Load(config, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := cfg.ValidateKeys(false); err != nil {
		t.Errorf("the keys after init: %v, want them accepted", err)
	}
}

// With the option, dfs start over empty storage and neither key file there
// creates both, prints each once, and serves the node.
func TestStartInitialisesWithBothKeyFilesMissing(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	b := missingKeys(t, dir)

	stdout, _ := serveWith(t, b.write(t, dir), []string{initEmpty})

	for role, file := range map[string]string{"storage": b.key, "protocol": b.protocol} {
		if n := strings.Count(stdout, createdNotice(role, file)); n != 1 {
			t.Errorf("standard output %q: %s key notice printed %d times, want once", stdout, role, n)
		}

		if _, err := os.Stat(file); err != nil {
			t.Errorf("the %s key file after the start: %v, want it created", role, err)
		}
	}
}

// An init stopped after it created the storage key file and before the
// protocol one is completed by the next run: the storage file stays as it
// was, unannounced, and the protocol file is created and announced.
func TestInitCompletesTheKeyFilesOfAStoppedRun(t *testing.T) {
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	b := missingKeys(t, dir)

	raw, err := os.ReadFile(roleKeyFile(t, "storage"))
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(b.key, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runDfs("init", "--config", b.write(t, dir))
	if err != nil {
		t.Fatalf("dfs init: %v", err)
	}

	if strings.Contains(out, "storage key file") ||
		strings.Count(out, createdNotice("protocol", b.protocol)) != 1 {
		t.Errorf("dfs init output %q: want only the protocol key file announced, once", out)
	}

	if after, err := os.ReadFile(b.key); err != nil || !bytes.Equal(after, raw) {
		t.Errorf("storage key file after init: %v, want it byte-identical", err)
	}

	if _, err := os.Stat(b.protocol); err != nil {
		t.Errorf("protocol key file after init: %v, want it created", err)
	}
}

// A lost protocol key file is never replaced by a new key: over an
// installation that is finished dfs init says so, over one left unfinished
// it names the file and the ways out, and neither leaves a key file or
// writes in the journal directory.
func TestInitNeverReplacesALostProtocolKey(t *testing.T) {
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	t.Run("a finished installation", func(t *testing.T) {
		dir := t.TempDir()
		skipUnsuitableMount(t, dir)

		b := missingKeys(t, dir)
		config := b.write(t, dir)

		if _, err := runDfs("init", "--config", config); err != nil {
			t.Fatalf("first dfs init: %v", err)
		}

		if err := os.Remove(b.protocol); err != nil {
			t.Fatal(err)
		}

		out, err := runDfs("init", "--config", config)
		if !errors.Is(err, install.ErrInstalled) || out != "" {
			t.Errorf("dfs init again: got %q, %v; want nothing printed and ErrInstalled", out, err)
		}

		noFile(t, "protocol key file", b.protocol)
	})

	t.Run("an unfinished installation", func(t *testing.T) {
		dir := t.TempDir()
		skipUnsuitableMount(t, dir)

		b := missingKeys(t, dir)
		b.key = "" // a storage key that is there

		db, err := badgerkv.Open(badgerkv.Options{Dir: b.store, NodeID: testNode})
		if err != nil {
			t.Fatal(err)
		}

		if err := errors.Join(metadata.Init(t.Context(), db, [16]byte{1}), db.Close()); err != nil {
			t.Fatal(err)
		}

		out, err := runDfs("init", "--config", b.write(t, dir))
		if !errors.Is(err, fs.ErrNotExist) || out != "" ||
			!strings.Contains(err.Error(), "the protocol key file "+b.protocol) ||
			!strings.Contains(err.Error(), "put the file back") ||
			!strings.Contains(err.Error(), "create one") {
			t.Errorf(
				"dfs init: got %q, %v; want nothing printed and the file and both ways out named",
				out,
				err,
			)
		}

		noFile(t, "protocol key file", b.protocol)
		isEmpty(t, "journal directory", b.journal)
	})
}

// A protocol key file the passphrase does not open is refused before the
// metadata store opens, and so is one to create with no passphrase set or in
// a directory that does not exist.
func TestInitChecksTheProtocolKeyBeforeTheStore(t *testing.T) {
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	t.Run("another passphrase", func(t *testing.T) {
		dir := t.TempDir()
		b := missingKeys(t, dir)
		b.key = ""

		raw, err := keyprovider.GenerateWeakKeyFile("another passphrase")
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(b.protocol, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		_, err = runDfs("init", "--config", b.write(t, dir))
		if !errors.Is(err, keyprovider.ErrUnwrapFailed) ||
			!strings.Contains(err.Error(), "opening the protocol key") {
			t.Errorf("dfs init: %v, want ErrUnwrapFailed opening the protocol key", err)
		}

		noStore(t, dir)
	})

	t.Run("no passphrase", func(t *testing.T) {
		dir := t.TempDir()
		b := missingKeys(t, dir)
		config := b.write(t, dir)
		t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", "")

		_, err := runDfs("init", "--config", config)
		if !errors.Is(err, keyprovider.ErrPassphraseMissing) {
			t.Errorf("dfs init: %v, want ErrPassphraseMissing", err)
		}

		isEmpty(t, "key directory", filepath.Dir(b.key))
		noStore(t, dir)
	})

	t.Run("no passphrase for the protocol key file alone", func(t *testing.T) {
		dir := t.TempDir()
		b := missingKeys(t, dir)
		b.key = ""
		config := b.write(t, dir)
		t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", "")

		_, err := runDfs("init", "--config", config)
		if !errors.Is(err, keyprovider.ErrPassphraseMissing) ||
			!strings.Contains(err.Error(), "the key file "+b.protocol+" does not exist") {
			t.Errorf("dfs init: %v, want ErrPassphraseMissing naming the missing %s", err, b.protocol)
		}

		noStore(t, dir)
	})

	t.Run("no directory for the protocol key file", func(t *testing.T) {
		dir := t.TempDir()
		b := missingKeys(t, dir)
		b.protocol = filepath.Join(dir, "nowhere", "protocol.key")

		out, err := runDfs("init", "--config", b.write(t, dir))
		if !errors.Is(err, fs.ErrNotExist) || out != "" ||
			!strings.Contains(err.Error(), "the key file "+b.protocol+" does not exist") {
			t.Errorf("dfs init: got %q, %v; want nothing printed and the missing %s named",
				out, err, b.protocol)
		}

		isEmpty(t, "key directory", filepath.Dir(b.key))
		noStore(t, dir)
	})
}

// writerFunc is a writer that calls itself.
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) {
	return f(p)
}

// When another run initialises the store after this one created its key
// files, the refusal names both files, so neither is taken for the other
// run's.
func TestInitNamesTheKeyFilesOfALostRace(t *testing.T) {
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	b := missingKeys(t, dir)

	cfg, err := bootstrap.Load(b.write(t, dir), nil)
	if err != nil {
		t.Fatal(err)
	}

	db := openTestStore(t, b.store)
	open := func(context.Context) (kv.KV, error) { return db, nil }

	// The other run commits once this one announced its second key file.
	out := writerFunc(func(p []byte) (int, error) {
		if strings.Contains(string(p), "created the protocol key file") {
			if err := metadata.Init(t.Context(), db, [16]byte{1}); err != nil {
				t.Errorf("the other run's init: %v", err)
			}
		}

		return io.Discard.Write(p)
	})

	_, err = initialise(t.Context(), out, cfg, newSystemClock(), open, "", "", false)
	if !errors.Is(err, install.ErrConcurrentInit) ||
		!strings.Contains(err.Error(), b.key) || !strings.Contains(err.Error(), b.protocol) {
		t.Errorf(
			"init that lost the race: %v, want ErrConcurrentInit naming %s and %s",
			err,
			b.key,
			b.protocol,
		)
	}
}
