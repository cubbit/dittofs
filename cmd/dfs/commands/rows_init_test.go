//go:build unix

package commands

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
)

// The tests below run RFC 13 §9's row on explicit initialisation through the
// real dfs init and dfs start, over a Badger store, a key file and, unless a
// test says why not, two journal directories.

// goldenNodeID is RFC 28 §2.1's node-id layout for the identity 00..0f,
// written by hand: the magic, the identity, and the CRC32C of those 20 bytes,
// little-endian.
var goldenNodeID = []byte{
	'D', 'N', 'I', '1',
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
	0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
	0x75, 0x63, 0xa2, 0x5a,
}

// otherNode is an identity no test installs with.
const otherNode = "01112233-4455-6677-8899-aabbccddeeff"

// twoDevices is an installation made by dfs init under a new temporary
// directory: its directory, its two journal directories, its bootstrap
// file's fields and the bootstrap's path.
type twoDevices struct {
	dir, first, second, config string
	b                          bootstrapFile
}

// installTwo runs dfs init over two empty journal directories, a store and a
// key file, the node's identity node in the bootstrap.
func installTwo(t *testing.T, node string) twoDevices {
	t.Helper()
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	in := twoDevices{
		dir:    dir,
		first:  filepath.Join(dir, "device1"),
		second: filepath.Join(dir, "device2"),
	}
	for _, d := range []string{in.first, in.second} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	in.b = bootstrapFile{
		store: filepath.Join(dir, "store"),
		node:  node,
		key:   storageKeyFile(t, dir),
	}
	in.config = withJournals(t, dir, in.b, in.first, in.second)
	t.Setenv(adminPasswordEnv, adminPassword)

	args := []string{"init", "--config", in.config, "--admin-password-env", adminPasswordEnv}
	if _, err := runDfs(args...); err != nil {
		t.Fatalf("dfs init: %v", err)
	}

	return in
}

// namesBoth fails t unless the start over in refused, its first error naming
// both journal directories and holding want, and every file under the
// installation, the store's included, byte-equal to before.
func (in twoDevices) namesBoth(t *testing.T, config, want string, before map[string]string) {
	t.Helper()

	code, _, log := refusedWith(t, config)

	if line := firstError(log); code == 0 || !strings.Contains(line, want) ||
		!strings.Contains(line, in.first) || !strings.Contains(line, in.second) {
		t.Errorf(
			"dfs start: exit %d, error %q\nwant non-zero, %q, naming %s and %s",
			code,
			line,
			want,
			in.first,
			in.second,
		)
	}

	unchanged(t, in.dir, before)
}

// unchanged fails t unless every file under dir is byte-equal to before, a
// snapshot of dir, naming the first path, in order, that was created, removed
// or changed.
func unchanged(t *testing.T, dir string, before map[string]string) {
	t.Helper()

	after := snapshot(t, dir)

	paths := make([]string, 0, len(before)+len(after))
	for path := range before {
		paths = append(paths, path)
	}

	for path := range after {
		if _, ok := before[path]; !ok {
			paths = append(paths, path)
		}
	}

	slices.Sort(paths)

	for _, path := range paths {
		was, had := before[path]
		is, has := after[path]

		what := ""

		switch {
		case !had:
			what = "created"
		case !has:
			what = "removed"
		case was != is:
			what = "changed"
		default:
			continue
		}

		t.Errorf("the refusal %s %s, want every file under %s as it was", what, path, dir)

		return
	}
}

// nodeIDCopy is the node-id file in journal directory dir.
func nodeIDCopy(t *testing.T, dir string) []byte {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(dir, "node-id"))
	if err != nil {
		t.Fatalf("read the node-id copy in %s: %v", dir, err)
	}

	return b
}

// encodedNodeID is RFC 28 §2.1's node-id layout for id, built apart from the
// code under test.
func encodedNodeID(id uuid.UUID) []byte {
	b := append([]byte("DNI1"), id[:]...)
	return binary.LittleEndian.AppendUint32(b, crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli)))
}

// flipped is a copy of b with the lowest bit of its byte i flipped.
func flipped(b []byte, i int) []byte {
	out := bytes.Clone(b)
	out[i] ^= 0x01

	return out
}

// formatInstallation is the installation ID the format file in dir records.
func formatInstallation(t *testing.T, dir string) [16]byte {
	t.Helper()

	_, inst, err := journal.ReadFormat(t.Context(), dir)
	if err != nil {
		t.Fatalf("read the format file in %s: %v", dir, err)
	}

	return inst
}

// emptied replaces journal directory dir by an empty one.
func emptied(t *testing.T, dir string) {
	t.Helper()

	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

// isEmpty fails t unless directory dir holds no entry.
func isEmpty(t *testing.T, what, dir string) {
	t.Helper()

	if ents, err := os.ReadDir(dir); err != nil || len(ents) != 0 {
		t.Errorf("%s %s: %d entries (%v), want it empty", what, dir, len(ents), err)
	}
}

// A start over an empty store directory and two empty journal directories,
// the key file named and absent, refuses as not initialised and creates
// nothing: no store, no key file, no file anywhere under the installation.
func TestInitRowStartOnEmptyStorageCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)
	first, second := filepath.Join(dir, "device1"), filepath.Join(dir, "device2")
	config, key := emptyStorage(t, dir, first, second)
	before := snapshot(t, dir)

	code, _, log := refusedWith(t, config)

	if code == 0 || !strings.Contains(log, "Error: the start check: the node is not initialised") {
		t.Errorf(
			"dfs start over empty storage: exit %d, log:\n%s\nwant non-zero, not initialised",
			code,
			log,
		)
	}

	noFile(t, "store directory", filepath.Join(dir, "store"))
	noFile(t, "key file", key)
	isEmpty(t, "first journal directory", first)
	isEmpty(t, "second journal directory", second)

	unchanged(t, dir, before)
}

// With the option, a start over empty storage and two journal directories
// creates one installation: the store's installation ID is the one both
// format files record, and both directories hold the same node-id. Whether
// the node then serves is not asserted: the engine serves one journal device
// only, and the option's serving over one is the start option's own test.
func TestInitRowOptionCreatesOverTwoDirectories(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)
	first, second := filepath.Join(dir, "device1"), filepath.Join(dir, "device2")
	config, _ := emptyStorage(t, dir, first, second)

	_, _, log := runWith(t, config, initEmpty)

	in, _ := readInstallation(t, filepath.Join(dir, "store"))
	for _, d := range []string{first, second} {
		if got := formatInstallation(t, d); got != in.ID {
			t.Errorf(
				"format file in %s: installation %x, want the store's %x\n%s",
				d,
				got,
				in.ID,
				log,
			)
		}
	}

	want := encodedNodeID(uuid.MustParse(nodeUUID))
	for _, d := range []string{first, second} {
		if got := nodeIDCopy(t, d); !bytes.Equal(got, want) {
			t.Errorf("node-id in %s: % x, want % x", d, got, want)
		}
	}
}

// After dfs init, the store's installation ID is the one both format files
// record, and each journal directory holds one node-id, the bootstrap's
// identity, byte-equal in both.
func TestInitRowInitWritesOneIdentity(t *testing.T) {
	in := installTwo(t, nodeUUID)

	got, _ := readInstallation(t, in.b.store)
	for _, d := range []string{in.first, in.second} {
		if f := formatInstallation(t, d); f != got.ID {
			t.Errorf("format file in %s: installation %x, want the store's %x", d, f, got.ID)
		}
	}

	want := encodedNodeID(uuid.MustParse(nodeUUID))
	for _, d := range []string{in.first, in.second} {
		if c := nodeIDCopy(t, d); !bytes.Equal(c, want) {
			t.Errorf("node-id in %s: % x, want % x", d, c, want)
		}
	}
}

// With every node-id copy deleted and no identity in the bootstrap, a start
// refuses, naming both directories, and generates none: no copy is written,
// and every file under the installation is byte-equal before and after.
func TestInitRowNoCopyAndNoIdentityRefuses(t *testing.T) {
	in := installTwo(t, nodeUUID)
	for _, d := range []string{in.first, in.second} {
		if err := os.Remove(filepath.Join(d, "node-id")); err != nil {
			t.Fatal(err)
		}
	}

	b := in.b
	b.node = ""
	config := withJournals(t, in.dir, b, in.first, in.second)

	in.namesBoth(
		t,
		config,
		"no node-id copy and no node identity in the host file",
		snapshot(t, in.dir),
	)

	noFile(t, "node-id copy", filepath.Join(in.first, "node-id"))
	noFile(t, "node-id copy", filepath.Join(in.second, "node-id"))
}

// With the store's directory gone, as with its volume unmounted, a start
// reports the metadata store lost and creates nothing: no store directory,
// the journal directories byte-equal.
func TestInitRowStoreUnmountedReportsItLost(t *testing.T) {
	in := installTwo(t, nodeUUID)
	if err := os.RemoveAll(in.b.store); err != nil {
		t.Fatal(err)
	}

	before := snapshot(t, in.dir)

	code, _, log := refusedWith(t, in.config)

	if code == 0 || !strings.Contains(log, "Error: the start check: the metadata store is lost") {
		t.Errorf(
			"dfs start with the store gone: exit %d, log:\n%s\nwant non-zero, metadata store lost",
			code,
			log,
		)
	}

	noFile(t, "store directory", in.b.store)

	unchanged(t, in.dir, before)
}

// A node-id copy that does not parse refuses the start, naming its
// directory, and is never written over: one 23 bytes long, one 25 bytes long,
// one with another magic and one with a byte of its identity flipped, so its
// checksum fails, the last in the second directory too, so a check that reads
// only the first directory fails. The start refuses before anything is
// opened: every file under the installation, the store's included, is
// byte-equal before and after.
func TestInitRowBadCopyRefuses(t *testing.T) {
	good := encodedNodeID(uuid.MustParse(nodeUUID))
	for _, tc := range []struct {
		name   string
		copy   []byte
		second bool
	}{
		{"23 bytes", good[:23], false},
		{"25 bytes", append(bytes.Clone(good), 0), false},
		{"magic DNI2", append([]byte("DNI2"), good[4:]...), false},
		{"one byte flipped", flipped(good, 9), false},
		{"one byte flipped in the second", flipped(good, 9), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := installTwo(t, nodeUUID)

			bad := in.first
			if tc.second {
				bad = in.second
			}

			if err := os.WriteFile(filepath.Join(bad, "node-id"), tc.copy, 0o600); err != nil {
				t.Fatal(err)
			}

			before := snapshot(t, in.dir)

			code, _, log := refusedWith(t, in.config)

			if line := firstError(log); code == 0 ||
				!strings.Contains(
					line,
					"node-id copy does not parse",
				) || !strings.Contains(line, bad) {
				t.Errorf(
					"dfs start with a %s copy: exit %d, error %q\n"+
						"want non-zero, does not parse, naming %s",
					tc.name,
					code,
					line,
					bad,
				)
			}

			unchanged(t, in.dir, before)
		})
	}
}

// A node-id that is a symbolic link to a file holding a well-formed copy of
// the node's own identity refuses the start, naming its directory: the link
// is not followed, so its target is never taken as the copy, and every file
// under the installation, the link included, is as it was.
func TestInitRowLinkedCopyRefuses(t *testing.T) {
	in := installTwo(t, nodeUUID)
	link := filepath.Join(in.second, "node-id")
	target := filepath.Join(in.dir, "elsewhere")

	if err := os.Rename(link, target); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	before := snapshot(t, in.dir)

	code, _, log := refusedWith(t, in.config)

	if line := firstError(log); code == 0 ||
		!strings.Contains(line, "node-id copy cannot be read") ||
		!strings.Contains(line, in.second) || !strings.Contains(line, "symbolic link") {
		t.Errorf(
			"dfs start with a link to a copy at node-id: exit %d, error %q\n"+
				"want non-zero, cannot be read, a symbolic link, naming %s",
			code,
			line,
			in.second,
		)
	}

	if got, err := os.Readlink(link); err != nil || got != target {
		t.Errorf("node-id in %s after the refusal: link to %q, %v, want %q", in.second, got, err, target)
	}

	unchanged(t, in.dir, before)
}

// A bootstrap with no node.id over a journal directory holding its copy:
// the start takes the node's identity from the copy and answers ready. The
// installation has one journal, as a node serves no more yet.
func TestInitRowCopyAndNoIdentityServes(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	dev := filepath.Join(dir, "device")
	if err := os.Mkdir(dev, 0o700); err != nil {
		t.Fatal(err)
	}

	b := bootstrapFile{
		store: filepath.Join(dir, "store"),
		node:  nodeUUID,
		key:   storageKeyFile(t, dir),
	}
	config := withJournals(t, dir, b, dev)
	t.Setenv(adminPasswordEnv, adminPassword)

	args := []string{"init", "--config", config, "--admin-password-env", adminPasswordEnv}
	if _, err := runDfs(args...); err != nil {
		t.Fatalf("dfs init: %v", err)
	}

	b.node = ""
	// No clean stop is required here: the engine's stop sometimes misses its
	// bound. TestStartServesUntilSIGTERM requires it.
	cmd, _, out, _ := readyWith(t, withJournals(t, dir, b, dev), nil)

	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill the ready start: %v", err)
	}
	// The log ends once the child has exited, so nothing writes under dir.
	_, _ = io.Copy(io.Discard, out)

	want := encodedNodeID(uuid.MustParse(nodeUUID))
	if c := nodeIDCopy(t, dev); !bytes.Equal(c, want) {
		t.Errorf("node-id after the start: % x, want % x", c, want)
	}
}

// Over storage holding nothing, a bootstrap with no node.id names no
// identity to open a store under: a start with --initialise-if-empty
// refuses, creating nothing, since a start generates no identity.
func TestInitRowEmptyStorageAndNoIdentityRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, config string) string
		want string
	}{
		{
			name: "start --initialise-if-empty",
			run: func(t *testing.T, config string) string {
				code, _, log := refusedWith(t, config, initEmpty)
				if code == 0 {
					t.Errorf("dfs start %s: exit 0, want non-zero", initEmpty)
				}

				return firstError(log)
			},
			want: "no node-id copy and no node identity in the host file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			skipUnsuitableMount(t, dir)

			dev := filepath.Join(dir, "device")
			_, key := emptyStorage(t, dir, dev)
			store := filepath.Join(dir, "store")
			config := withJournals(t, dir, bootstrapFile{store: store, key: key}, dev)

			if got := tc.run(t, config); !strings.Contains(got, tc.want) {
				t.Errorf("dfs %s with no node.id: %q, want %q", tc.name, got, tc.want)
			}

			noFile(t, "store directory", store)
			noFile(t, "storage key", key)
			isEmpty(t, "journal directory after the refusal", dev)
		})
	}
}

// Two journal directories whose node-id copies differ, both well formed:
// the start refuses, naming both directories, and leaves every file as it
// was.
func TestInitRowTwoCopiesDifferRefuses(t *testing.T) {
	in := installTwo(t, nodeUUID)

	other := encodedNodeID(uuid.MustParse(otherNode))
	if err := os.WriteFile(filepath.Join(in.second, "node-id"), other, 0o600); err != nil {
		t.Fatal(err)
	}

	in.namesBoth(t, in.config, "node-id copies differ", snapshot(t, in.dir))
}

// The node's identity changed in the bootstrap, both copies naming the old
// one: the start refuses, naming the directories, and leaves every copy, and
// every other file, as it was.
func TestInitRowIdentityChangedRefuses(t *testing.T) {
	in := installTwo(t, nodeUUID)
	b := in.b
	b.node = otherNode
	config := withJournals(t, in.dir, b, in.first, in.second)

	in.namesBoth(t, config, "node-id copy differs from the host file", snapshot(t, in.dir))
}

// dfs init with the identity 00..0f in the bootstrap writes RFC 28 §2.1's 24
// golden bytes as the node-id of both journal directories.
func TestInitRowGoldenVector(t *testing.T) {
	in := installTwo(t, "00010203-0405-0607-0809-0a0b0c0d0e0f")

	for _, d := range []string{in.first, in.second} {
		if got := nodeIDCopy(t, d); !bytes.Equal(got, goldenNodeID) {
			t.Errorf("node-id in %s: % x, want the golden % x", d, got, goldenNodeID)
		}
	}
}

// A recorded journal device replaced by an empty directory: the start writes
// nothing into it, so the directory stays fit for a new journal, whose Init
// then succeeds. The start must end on the engine's refusal of two devices,
// which comes after the step writing missing node-id copies, so that step ran
// and still wrote nothing. The step writing its copy afterwards is not run:
// dfs init refuses a finished installation, so no command re-initialises one
// device yet (tracked in #6807).
func TestInitRowReplacedDeviceLeftEmpty(t *testing.T) {
	in := installTwo(t, nodeUUID)
	emptied(t, in.second)

	code, _, log := runWith(t, in.config)

	if line := firstError(log); code == 0 ||
		!strings.Contains(line, "more than one journal device") {
		t.Errorf(
			"dfs start with a replaced device: exit %d, error %q\n"+
				"want non-zero, the engine's refusal of more than one journal device",
			code,
			line,
		)
	}

	isEmpty(t, "replaced journal directory after the start", in.second)

	fresh := [16]byte{'n', 'e', 'w'}

	_, err := journal.Init(t.Context(), in.second, fresh, journaltest.SuitableMount())
	if err != nil {
		t.Errorf(
			"journal Init on the replaced directory after the start: %v, want it to succeed\n%s",
			err,
			log,
		)
	}
}

// servedShare is an installation over one journal directory, the device, as
// crashInstall makes it, with one share created through the API and served.
// It returns the bootstrap's path, the device and the share.
func servedShare(t *testing.T) (string, string, string) {
	t.Helper()
	config, ns := crashInstall(t, nil)
	dev := filepath.Join(filepath.Dir(config), "device")
	c := serve(t, config)

	sh, err := c.api.CreateShare(t.Context(), apiv1.NewShare{
		Spec: apiv1.ShareSpec{Name: "row", Path: "/row", Namespace: uuid.UUID(ns).String()},
		ExportPolicy: apiv1.ExportPolicySpec{
			Flavors: []string{"sys"},
			Clients: []apiv1.ClientRule{},
		},
	})
	if err != nil {
		t.Fatalf("POST /shares: %v\n%s", err, c.output())
	}

	poll(
		t,
		c,
		"the share served",
		func(ctx context.Context) (client.Tagged[apiv1.ShareSpec, apiv1.ShareStatus], error) {
			return c.api.Shares().Get(ctx, sh.ID)
		},
		func(s client.Tagged[apiv1.ShareSpec, apiv1.ShareStatus]) bool {
			return applied(s.Status)
		},
	)
	c.stop(t)

	return config, dev, sh.ID
}

// refusedAtStart reports whether log holds the engine's refusal of share at
// start for why.
func refusedAtStart(log, share, why string) bool {
	for line := range strings.SplitSeq(log, "\n") {
		if strings.Contains(line, "share refused at start") && strings.Contains(line, share) &&
			strings.Contains(line, why) {
			return true
		}
	}

	return false
}

// A journal directory emptied, the identity named in the bootstrap: the start
// reports the journal missing, as the journal_lost condition on that device
// and as its share's refusal, and lays no new journal over it. One journal
// directory: the engine serves one device only, and over two it refuses the
// start before it opens any journal.
func TestInitRowJournalEmptiedReportsItMissing(t *testing.T) {
	config, dev, share := servedShare(t)
	emptied(t, dev)

	c := serve(t, config)
	h, err := c.api.Health(t.Context())
	c.stop(t)

	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}

	lost := false
	for _, cond := range h.Conditions {
		lost = lost || cond.Name == "journal_lost" && cond.Subject == dev
	}

	if !lost {
		t.Errorf("health after the start: %+v, want journal_lost on %s", h.Conditions, dev)
	}

	if !refusedAtStart(
		c.output(),
		share,
		"the journal recorded for the device is missing or foreign",
	) {
		t.Errorf("log: no refusal of share %s as its journal missing:\n%s", share, c.output())
	}

	isEmpty(t, "emptied journal directory after the start", dev)
}

// With every node-id copy deleted and a new identity in the bootstrap, the
// start writes no copy and refuses the journal's share as not recorded,
// never as the metadata store lost. One journal directory, as for the
// emptied journal above.
func TestInitRowNewIdentityRefusesTheShares(t *testing.T) {
	config, dev, share := servedShare(t)
	if err := os.Remove(filepath.Join(dev, "node-id")); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}

	body = bytes.Replace(body, []byte(nodeUUID), []byte(otherNode), 1)
	if err := os.WriteFile(config, body, 0o600); err != nil {
		t.Fatal(err)
	}

	c := serve(t, config)
	c.stop(t)

	if !refusedAtStart(c.output(), share, "no journal is recorded for the device") {
		t.Errorf("log: no refusal of share %s as not recorded:\n%s", share, c.output())
	}

	if strings.Contains(c.output(), "metadata store is lost") {
		t.Errorf(
			"log names the metadata store lost, want the share refused as not recorded:\n%s",
			c.output(),
		)
	}

	noFile(t, "node-id copy", filepath.Join(dev, "node-id"))
}

// dfs init stopped partway, its last journal directory holding a stray file,
// and run again once the file is removed, finishes with the installation ID
// of the first run in the store and every format file, and one identity in
// every directory; a third run is refused as a finished installation. Over
// one directory the store is initialised and its journal refused; over two,
// the first journal is initialised too. The start then serves only over one:
// the engine serves one journal device only.
func TestInitRowInterruptedInitRunAgain(t *testing.T) {
	for _, devices := range []int{1, 2} {
		t.Run(
			map[int]string{1: "one directory", 2: "two directories"}[devices],
			func(t *testing.T) {
				dir := t.TempDir()
				skipUnsuitableMount(t, dir)

				var devs []string

				for i := range devices {
					d := filepath.Join(dir, "device"+string(rune('1'+i)))
					if err := os.Mkdir(d, 0o700); err != nil {
						t.Fatal(err)
					}

					devs = append(devs, d)
				}

				last := devs[len(devs)-1]

				stray := filepath.Join(last, "stray")
				if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}

				b := bootstrapFile{
					store: filepath.Join(dir, "store"),
					node:  nodeUUID,
					key:   storageKeyFile(t, dir),
				}
				config := withJournals(t, dir, b, devs...)
				t.Setenv(adminPasswordEnv, adminPassword)
				args := []string{
					"init",
					"--config",
					config,
					"--admin-password-env",
					adminPasswordEnv,
				}

				if _, err := runDfs(args...); err == nil ||
					!strings.Contains(err.Error(), "directory is not empty") {
					t.Fatalf(
						"dfs init with a stray file in %s: %v, want refused as not empty",
						last,
						err,
					)
				}

				first, _ := readInstallation(t, b.store)
				if err := os.Remove(stray); err != nil {
					t.Fatal(err)
				}

				if _, err := runDfs(args...); err != nil {
					t.Fatalf("dfs init run again: %v", err)
				}

				again, _ := readInstallation(t, b.store)
				if again.ID != first.ID {
					t.Errorf(
						"installation ID after the rerun: %x, want the first run's %x",
						again.ID,
						first.ID,
					)
				}

				want := encodedNodeID(uuid.MustParse(nodeUUID))

				for _, d := range devs {
					if f := formatInstallation(t, d); f != first.ID {
						t.Errorf("format file in %s: installation %x, want %x", d, f, first.ID)
					}

					if c := nodeIDCopy(t, d); !bytes.Equal(c, want) {
						t.Errorf("node-id in %s: % x, want % x", d, c, want)
					}
				}

				if _, err := runDfs(args...); err == nil ||
					!strings.Contains(err.Error(), "already initialised") {
					t.Errorf("dfs init a third time: %v, want refused as already initialised", err)
				}

				if devices == 1 {
					serveWith(t, config, nil)
				}
			},
		)
	}
}

// clockCeilings lists the nodes whose clock ceiling the store under dir
// holds, but testNode's, which this read's own open writes.
func clockCeilings(t *testing.T, dir string) []entity.NodeID {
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

	const ceilingKeyLen = 1 + keys.IDLen + 1

	var nodes []entity.NodeID

	err = db.View(t.Context(), func(r kv.Reader) error {
		for kvp, err := range r.Scan([]byte{keys.KindN}, nil) {
			if err != nil {
				return err
			}

			k := kvp.Key
			if len(k) != ceilingKeyLen || k[len(k)-1] != keys.NClk {
				continue
			}

			if n := entity.NodeID(k[1 : 1+keys.IDLen]); n != testNode {
				nodes = append(nodes, n)
			}
		}

		return nil
	})
	if err != nil {
		t.Fatalf("scan the clock ceilings: %v", err)
	}

	return nodes
}

// copyIdentity is the identity a well formed node-id copy names.
func copyIdentity(t *testing.T, c []byte) entity.NodeID {
	t.Helper()

	const magicLen, crcLen = 4, 4
	if len(c) != magicLen+keys.IDLen+crcLen {
		t.Fatalf("node-id copy: %d bytes, want %d", len(c), magicLen+keys.IDLen+crcLen)
	}

	return entity.NodeID(c[magicLen : magicLen+keys.IDLen])
}

// initArgs is dfs init over config, the administrator's password and the
// passphrase of a key file it creates in the environment.
func initArgs(t *testing.T, config string) []string {
	t.Helper()
	t.Setenv(adminPasswordEnv, adminPassword)
	t.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", storagePassphrase)

	return []string{"init", "--config", config, "--admin-password-env", adminPasswordEnv}
}

// dfs init over empty storage and a bootstrap with no node.id generates the
// node's identity, writes it in every journal directory, and opens the store
// under it: the store's only clock ceiling names the copies' identity.
func TestInitRowNoIdentityGenerates(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	devs := []string{filepath.Join(dir, "device1"), filepath.Join(dir, "device2")}
	_, key := emptyStorage(t, dir, devs...)
	store := filepath.Join(dir, "store")
	config := withJournals(t, dir, bootstrapFile{store: store, key: key}, devs...)

	if _, err := runDfs(initArgs(t, config)...); err != nil {
		t.Fatalf("dfs init with no node.id: %v, want it to initialise", err)
	}

	first := nodeIDCopy(t, devs[0])
	if second := nodeIDCopy(t, devs[1]); !bytes.Equal(second, first) {
		t.Errorf("node-id in %s: % x, want the one in %s, % x", devs[1], second, devs[0], first)
	}

	id := copyIdentity(t, first)
	if id == (entity.NodeID{}) {
		t.Errorf("node-id in %s names the zero identity, want a generated one", devs[0])
	}

	if got := clockCeilings(t, store); !slices.Equal(got, []entity.NodeID{id}) {
		t.Errorf("clock ceilings in the store: %x, want only the copies' %x", got, id)
	}
}

// dfs init with no node.id, stopped after the first journal directory got
// its copy, and run again: the rerun adopts that copy instead of generating
// another, and opens the store under it.
func TestInitRowNoIdentityRerunAdopts(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	devs := []string{filepath.Join(dir, "device1"), filepath.Join(dir, "device2")}
	_, key := emptyStorage(t, dir, devs...)
	store := filepath.Join(dir, "store")
	config := withJournals(t, dir, bootstrapFile{store: store, key: key}, devs...)

	stray := filepath.Join(devs[1], "stray")
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	args := initArgs(t, config)
	if _, err := runDfs(args...); err == nil ||
		!strings.Contains(err.Error(), "directory is not empty") {
		t.Fatalf("dfs init with a stray file in %s: %v, want refused as not empty", devs[1], err)
	}

	want := nodeIDCopy(t, devs[0])
	if err := os.Remove(stray); err != nil {
		t.Fatal(err)
	}

	if _, err := runDfs(args...); err != nil {
		t.Fatalf("dfs init run again: %v", err)
	}

	for _, d := range devs {
		if c := nodeIDCopy(t, d); !bytes.Equal(c, want) {
			t.Errorf("node-id in %s after the rerun: % x, want the first run's % x", d, c, want)
		}
	}

	id := copyIdentity(t, want)
	if got := clockCeilings(t, store); !slices.Equal(got, []entity.NodeID{id}) {
		t.Errorf("clock ceilings in the store: %x, want only the copies' %x", got, id)
	}
}

// A rerun of dfs init with no node.id, over a store the first run
// initialised and a journal list that names a directory of another
// installation, takes nothing from that directory (RFC 13 §2.2): this
// installation's directory gets an identity other than the copy there, and
// the other directory is refused.
func TestInitRowNoIdentityTakesNothingFromAnotherInstallation(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	otherDir := filepath.Join(dir, "other")
	if err := os.Mkdir(otherDir, 0o700); err != nil {
		t.Fatal(err)
	}

	foreign := filepath.Join(otherDir, "device")
	_, otherKey := emptyStorage(t, otherDir, foreign)
	other := bootstrapFile{store: filepath.Join(otherDir, "store"), node: otherNode, key: otherKey}

	if _, err := runDfs(initArgs(t, withJournals(t, otherDir, other, foreign))...); err != nil {
		t.Fatalf("dfs init of the other installation: %v", err)
	}

	dev := filepath.Join(dir, "device")
	_, key := emptyStorage(t, dir, dev)
	b := bootstrapFile{store: filepath.Join(dir, "store"), key: key}

	stray := filepath.Join(dev, "stray")
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := runDfs(initArgs(t, withJournals(t, dir, b, dev))...); err == nil ||
		!strings.Contains(err.Error(), "directory is not empty") {
		t.Fatalf("dfs init with a stray file in %s: %v, want refused as not empty", dev, err)
	}

	if err := os.Remove(stray); err != nil {
		t.Fatal(err)
	}

	_, err := runDfs(initArgs(t, withJournals(t, dir, b, dev, foreign))...)
	if err == nil || !strings.Contains(err.Error(), foreign+" holds installation") {
		t.Fatalf("dfs init over %s: %v, want it refused as another installation's", foreign, err)
	}

	got := copyIdentity(t, nodeIDCopy(t, dev))
	if want := entity.NodeID(uuid.MustParse(otherNode)); got == want {
		t.Errorf(
			"node-id in %s: %x, the other installation's copy, want another identity",
			dev,
			got,
		)
	}

	if got == (entity.NodeID{}) {
		t.Errorf("node-id in %s names the zero identity, want a generated one", dev)
	}
}

// dfs init with no node.id over two copies that differ refuses, naming both
// directories, before it opens the store.
func TestInitRowNoIdentityRefusesDifferingCopies(t *testing.T) {
	dir := t.TempDir()
	skipUnsuitableMount(t, dir)

	devs := []string{filepath.Join(dir, "device1"), filepath.Join(dir, "device2")}
	_, key := emptyStorage(t, dir, devs...)
	store := filepath.Join(dir, "store")
	config := withJournals(t, dir, bootstrapFile{store: store, key: key}, devs...)

	for i, n := range []string{nodeUUID, otherNode} {
		c := encodedNodeID(uuid.MustParse(n))
		if err := os.WriteFile(filepath.Join(devs[i], "node-id"), c, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	_, err := runDfs(initArgs(t, config)...)
	if err == nil || !strings.Contains(err.Error(), "node-id copies differ") ||
		!strings.Contains(err.Error(), devs[0]) || !strings.Contains(err.Error(), devs[1]) {
		t.Errorf(
			"dfs init over copies that differ: %v, want node-id copies differ naming %s and %s",
			err,
			devs[0],
			devs[1],
		)
	}

	noFile(t, "store directory", store)
}
