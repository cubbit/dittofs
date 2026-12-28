package node

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/settings"
)

// remoteTable is a table of the remote tier's sections alone.
func remoteTable() settings.Table {
	return settings.Table(content.Sections(nil))
}

// remoteKeys is every key RFC 13 Appendix B gives the remote store and the
// namespace for the remote tier.
var remoteKeys = []string{
	"encrypts", "remote.block_format_version", "remote.block_target", "remote.bucket", "remote.credential",
	"remote.endpoint", "remote.escrowed", "remote.kmip_client_key", "remote.materials", "remote.prefix",
	"remote.region", "remote.require", "remote.storage_class", "remote.transforms", "remote.trust_roots",
}

// The remote tier's sections agree with Appendix B on every key's scope,
// class and write role, declare exactly its fifteen remote-tier keys, and leave no
// remote key of Appendix B undeclared.
func TestAppendixBMatchesTheRemoteSections(t *testing.T) {
	t.Parallel()
	rows, err := parseAppendixB(readRFC13(t))
	if err != nil {
		t.Fatalf("parse Appendix B: %v", err)
	}

	failures, reported := compareAppendixB(t, rows, remoteTable())
	if len(failures) > 0 {
		t.Errorf("the remote sections and Appendix B disagree:\n%s", strings.Join(failures, "\n"))
	}
	for _, key := range reported {
		if strings.HasPrefix(key, "remote.") {
			t.Errorf("reported keys %v: %s is an Appendix B key the remote sections lack", reported, key)
		}
	}

	var got []string
	for _, k := range tableKeys(t, tableStore(t), remoteTable()) {
		got = append(got, k.Key)
	}
	slices.Sort(got)
	if !slices.Equal(got, remoteKeys) {
		t.Errorf("the remote sections declare %v, want %v", got, remoteKeys)
	}
}

// remoteCreds are two remote credential secrets the store's remote.credential
// row owns.
var remoteCreds = [2]entity.SecretRef{{0xc1, 15: 1}, {0xc1, 15: 2}}

// remoteFixture is a control plane holding remoteCreds, for the remote
// sections' writes to be judged over.
type remoteFixture struct{ st *metadata.Store }

func newRemoteFixture(t *testing.T) remoteFixture {
	t.Helper()
	f := remoteFixture{st: tableStore(t)}
	err := f.st.ControlPlane().Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		for _, ref := range remoteCreds {
			err := tx.PutSecret(entity.Secret{
				ID: ref, Kind: entity.SecretRemoteCredential, Version: 1, KeyID: "test",
				Owner: entity.SecretOwner{Scope: probeRemote, Key: "remote.credential"},
				Value: []byte("sealed"),
			}, 0)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("put the credential secrets: %v", err)
	}
	return f
}

// refValue is a reference row's value: the JSON list of the ref's 16 bytes.
func refValue(ref entity.SecretRef) string {
	b, err := json.Marshal(ref)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// testRoots is a PEM bundle of one self-signed CA certificate.
func testRoots(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// put writes key's value at scope beneath Check, as a stored record holds it.
func (f remoteFixture) put(t *testing.T, scope entity.SettingScope, key, value string) {
	t.Helper()
	putBeneathCheck(t, f.st, entity.Setting{Scope: scope, Key: key, Value: []byte(value)})
}

// storeRecord is a store record of its required keys alone.
var storeRecord = map[string]string{
	"remote.endpoint":   `"https://s3.example.test"`,
	"remote.bucket":     `"bucket"`,
	"remote.materials":  `{"key_file":"/etc/dittofs/master.key"}`,
	"remote.credential": refValue(remoteCreds[0]),
}

// record writes a store record of its required keys and its namespace's
// prefix beneath Check, leaving out the keys in skip.
func (f remoteFixture) record(t *testing.T, skip ...string) {
	t.Helper()
	for key, value := range storeRecord {
		if !slices.Contains(skip, key) {
			f.put(t, probeRemote, key, value)
		}
	}
	if !slices.Contains(skip, "remote.prefix") {
		f.put(t, probeNamespace, "remote.prefix", `"ns/"`)
	}
}

// check judges w as an operator's write, its scope holding content or not.
// The API answers every namespace as holding content today, so a namespace
// write with holds false is the gate a later, per-namespace answer reaches.
func (f remoteFixture) check(t *testing.T, w settings.Write, holds bool) error {
	t.Helper()
	answer := func(entity.SettingScope) (bool, error) { return holds, nil }
	return f.st.ControlPlane().Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		return remoteTable().Check(tx, entity.RoleOperator, w, answer)
	})
}

// putAt is the put of key's value at scope.
func putAt(scope entity.SettingScope, key, value string) settings.Write {
	return settings.Put(entity.Setting{
		Scope: scope, Key: key, Value: []byte(value),
		Schema: settings.Versions()[entity.FormatSettings].Max,
	})
}

// judged fails unless err wraps want and its text holds each of names; want
// nil asks for an accepted write.
func judged(t *testing.T, what string, err, want error, names ...string) {
	t.Helper()
	if want == nil {
		if err != nil {
			t.Errorf("%s: refused %v, want accepted", what, err)
		}
		return
	}
	if !errors.Is(err, want) {
		t.Errorf("%s: error %v, want %v", what, err, want)
		return
	}
	for _, n := range names {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("%s: refusal %q does not name %q", what, err, n)
		}
	}
}

// A record that omits each required key is refused, naming it.
func TestRemoteSectionsRequireTheirKeys(t *testing.T) {
	t.Parallel()
	for _, missing := range []string{"remote.endpoint", "remote.bucket", "remote.credential", "remote.materials"} {
		t.Run(missing, func(t *testing.T) {
			t.Parallel()
			f := newRemoteFixture(t)
			f.record(t, missing)
			err := f.check(t, putAt(probeRemote, "remote.region", `"eu-west-1"`), false)
			judged(t, "a record without "+missing, err, settings.ErrRequired, missing)
		})
	}

	f := newRemoteFixture(t)
	f.record(t)
	err := f.check(t, settings.Delete(probeNamespace, "remote.prefix"), false)
	judged(t, "a namespace without remote.prefix", err, settings.ErrRequired, "remote.prefix")
	err = f.check(t, settings.Delete(probeNamespace, "encrypts"), false)
	judged(t, "a namespace without encrypts", err, settings.ErrRequired, "encrypts")
}

// storeCreateLine opens a store create a page shows as a command to run.
var storeCreateLine = regexp.MustCompile(`^\s*(\$ )?dfsctl store create(\s|$)`)

// missingInStoreCreates is every required key a store create shown in text
// leaves out, each with the command's line, and how many commands were
// judged. A command shown with the error it answers is not judged.
func missingInStoreCreates(text string, required []string) (missing []string, judged int) {
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		if !storeCreateLine.MatchString(lines[i]) {
			continue
		}

		at, command := i+1, lines[i]
		for strings.HasSuffix(lines[i], `\`) && i+1 < len(lines) {
			i++
			command += "\n" + lines[i]
		}

		if i+1 < len(lines) && strings.HasPrefix(lines[i+1], "Error:") {
			continue
		}

		judged++

		for _, key := range required {
			flag := `--setting[ =]['"]?` + regexp.QuoteMeta(key) + `=`
			if key == "remote.credential" { // a file's content, never typed as a setting
				flag = `--credential-file[ =]`
			}

			if !regexp.MustCompile(flag).MatchString(command) {
				missing = append(missing, fmt.Sprintf("line %d: %s", at, key))
			}
		}
	}

	return missing, judged
}

// Every store create the README and the guide tell a reader to run states
// each key the node requires of a store, so none of them is refused as
// written. The generated command reference is not judged: it shows the flags,
// not a command to run.
func TestDocumentedStoreCreatesNameEveryRequiredSetting(t *testing.T) {
	t.Parallel()

	pages, err := filepath.Glob("../../docs/guide/*.md")
	if err != nil {
		t.Fatal(err)
	}

	required := remoteTable().RequiredAt(probeRemote.Kind)
	if len(required) == 0 {
		t.Fatal("the remote sections require no key of a store")
	}

	total := 0

	for _, page := range append(pages, "../../README.md") {
		if filepath.Base(page) == "cli.md" {
			continue
		}

		text, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}

		missing, judged := missingInStoreCreates(string(text), required)
		for _, m := range missing {
			t.Errorf("%s %s is required and not stated by this store create", page, m)
		}

		total += judged
	}

	if total == 0 {
		t.Error("no store create found in the README or the guide")
	}
}

// Each write of a remote key Check judges over a whole record whose trust
// roots are set: the bound and location gates, the block target's range, the
// reference and the block format version.
func TestRemoteSectionsCheck(t *testing.T) {
	t.Parallel()
	ns, rs := probeNamespace, probeRemote
	for _, tc := range []struct {
		name  string
		write settings.Write
		holds bool
		want  error
		names []string
	}{
		{"region changed on a store holding content", putAt(rs, "remote.region", `"eu-west-1"`), true, nil, nil},
		{"trust roots changed to the system's on a store holding content", putAt(rs, "remote.trust_roots", `""`), true, nil, nil},
		{"endpoint changed on a store holding content", putAt(rs, "remote.endpoint", `"https://other.example.test"`), true,
			settings.ErrUnproven, []string{"remote.endpoint"}},
		{"block target 512 KiB", putAt(rs, "remote.block_target", `"512KiB"`), false,
			settings.ErrInvalid, []string{"remote", "block_target", "1048576 to 67108864 bytes"}},
		{"block target 128 MiB", putAt(rs, "remote.block_target", `"128MiB"`), false,
			settings.ErrInvalid, []string{"remote", "block_target", "1048576 to 67108864 bytes"}},
		{"block target 1 MiB", putAt(rs, "remote.block_target", `"1MiB"`), false, nil, nil},
		{"block target 64 MiB", putAt(rs, "remote.block_target", `"64MiB"`), false, nil, nil},
		{"bucket changed with content", putAt(rs, "remote.bucket", `"other"`), true, settings.ErrBound, []string{"remote.bucket"}},
		{"endpoint changed without content", putAt(rs, "remote.endpoint", `"https://other.example.test"`), false,
			settings.ErrUnproven, []string{"remote.endpoint"}},
		{"credential changed without content", putAt(rs, "remote.credential", refValue(remoteCreds[1])), false,
			settings.ErrUnproven, []string{"remote.credential"}},
		{"bucket changed without content", putAt(rs, "remote.bucket", `"other"`), false, settings.ErrUnproven, []string{"remote.bucket"}},
		{"prefix changed, every namespace holding content to the API", putAt(ns, "remote.prefix", `"other/"`), true,
			settings.ErrBound, []string{"remote.prefix"}},
		{"prefix changed without content", putAt(ns, "remote.prefix", `"other/"`), false,
			settings.ErrUnproven, []string{"remote.prefix"}},
		{"plaintext in the credential", putAt(rs, "remote.credential", `"AKIAPLAINTEXT:hunter2"`), false,
			settings.ErrInvalid, []string{"remote.credential", "must be a secret reference"}},
		{"block format version 2", putAt(ns, "remote.block_format_version", `2`), false,
			settings.ErrFormatVersion, []string{"remote.block_format_version", "past this node's range"}},
		{"a prefix not ending in a slash", putAt(ns, "remote.prefix", `"x"`), false,
			settings.ErrInvalid, []string{`remote.prefix: does not end in "/"`}},
		{"a misspelled namespace key", putAt(ns, "remote.prefixes", `"x/"`), false,
			settings.ErrUnknownKey, []string{"did you mean remote.prefix?"}},
		{"block format version 0", putAt(ns, "remote.block_format_version", `0`), false,
			settings.ErrInvalid, []string{"remote.block_format_version"}},
		{"block format version 1", putAt(ns, "remote.block_format_version", `1`), false, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRemoteFixture(t)
			f.record(t)
			f.put(t, probeRemote, "remote.trust_roots", testRoots(t))
			err := f.check(t, tc.write, tc.holds)
			judged(t, tc.name, err, tc.want, tc.names...)
			if err != nil && strings.Contains(err.Error(), "hunter2") { // the plaintext case's value
				t.Errorf("%s: refusal %q prints the plaintext", tc.name, err)
			}
		})
	}
}

// Each first value is accepted: a location key with no row before the write,
// which the location gate passes as the record's first value, and a whole
// record judged as the API's create judges it, its rows written first and
// each key then judged as a put of the value it holds.
func TestRemoteSectionsAcceptFirstValues(t *testing.T) {
	t.Parallel()
	for key, value := range storeRecord {
		f := newRemoteFixture(t)
		f.record(t, key)
		judged(t, "the first "+key+" with no row before it", f.check(t, putAt(probeRemote, key, value), false), nil)
	}

	f := newRemoteFixture(t)
	f.record(t)
	for key, value := range storeRecord {
		judged(t, "the created record's "+key, f.check(t, putAt(probeRemote, key, value), false), nil)
	}
	judged(t, "the created namespace's remote.prefix", f.check(t, putAt(probeNamespace, "remote.prefix", `"ns/"`), true), nil)

	// A namespace created with no prefix is given its first one, though every
	// namespace holds content to the API: a first value is no change.
	f = newRemoteFixture(t)
	f.record(t, "remote.prefix")
	judged(t, "the first remote.prefix of a namespace holding content", f.check(t, putAt(probeNamespace, "remote.prefix", `"ns/"`), true), nil)
}

// readRemote reads the remote sections over f's store, failing on any
// section Read refuses.
func (f remoteFixture) readRemote(t *testing.T) *settings.Snapshot {
	t.Helper()
	snap, refused, err := settings.Read(t.Context(), f.st.Nodes(), remoteTable(), probeNode)
	if err != nil {
		t.Fatalf("read the remote sections: %v", err)
	}
	for sec, err := range refused {
		t.Fatalf("section %s refused: %v", sec, err)
	}
	return snap
}

// changedKeys is each key Diff lists from prev to cur.
func changedKeys(prev, cur *settings.Snapshot) []string {
	var out []string
	for _, ch := range settings.Diff(prev, cur) {
		out = append(out, ch.Key)
	}
	return out
}

// A record holding only the required keys reads as one holding Appendix B's
// defaults written out, so no key's value differs between the two; a value
// other than the default does differ, so the comparison can see one.
func TestRemoteSectionsDefaults(t *testing.T) {
	t.Parallel()
	f := newRemoteFixture(t)
	f.record(t)
	required := f.readRemote(t)

	for key, value := range map[string]string{
		"remote.region":        `"us-east-1"`,
		"remote.trust_roots":   `""`,
		"remote.storage_class": `"STANDARD"`,
		"remote.block_target":  `"4MiB"`,
	} {
		f.put(t, probeRemote, key, value)
	}
	f.put(t, probeNamespace, "remote.block_format_version", `1`)
	written := f.readRemote(t)
	if got := changedKeys(required, written); len(got) > 0 {
		t.Errorf("Appendix B's defaults written out change %v from the record of required keys alone", got)
	}

	f.put(t, probeRemote, "remote.block_target", `"8MiB"`)
	eight := f.readRemote(t)
	if got := changedKeys(written, eight); !slices.Equal(got, []string{"remote.block_target"}) {
		t.Errorf("block target 8MiB over 4MiB changes %v, want [remote.block_target]", got)
	}
	f.put(t, probeRemote, "remote.block_target", `"8192KiB"`)
	if got := changedKeys(eight, f.readRemote(t)); len(got) > 0 {
		t.Errorf("block target 8192KiB over 8MiB changes %v, want none", got)
	}
}

// decision: a block target stored with a leading zero before the grammar
// refused one is not read back. Reconcile holds its whole section back, with no
// value at all on a node where the section never ran, and another write to the
// section is refused, naming the key, until the row is rewritten or deleted,
// which both pass. Accepted since such a row is unlikely; a reader of the old
// grammar beside the new one would be two grammars for one value.
func TestRemoteSectionsLeadingZeroRow(t *testing.T) {
	t.Parallel()

	region := putAt(probeRemote, "remote.region", `"eu-west-1"`)
	for _, tc := range []struct {
		name string
		fix  settings.Write
	}{
		{"rewritten", putAt(probeRemote, "remote.block_target", `"8MiB"`)},
		{"deleted", settings.Delete(probeRemote, "remote.block_target")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRemoteFixture(t)
			f.record(t)
			f.put(t, probeRemote, "remote.block_target", `"08MiB"`)
			judged(t, "the region beside a leading-zero block target", f.check(t, region, false),
				settings.ErrInvalid, "block_target")
			judged(t, "the block target "+tc.name, f.check(t, tc.fix, false), nil)

			if tc.name == "rewritten" {
				f.put(t, probeRemote, "remote.block_target", `"8MiB"`)
			} else {
				del := func(tx entity.ControlPlaneTx) error {
					cur, _, err := tx.Setting(probeRemote, "remote.block_target")
					if err != nil {
						return err
					}

					return tx.DeleteSetting(probeRemote, "remote.block_target", cur.Generation)
				}

				err := f.st.ControlPlane().Write(t.Context(), entity.WriteMeta{}, del)
				if err != nil {
					t.Fatalf("delete the block target: %v", err)
				}
			}

			judged(t, "the region after the block target "+tc.name, f.check(t, region, false), nil)
		})
	}
}

// A block target out of range in the store is refused at start, through Read,
// naming the key and the range, never clamped.
func TestRemoteSectionsReadRefusesBlockTarget(t *testing.T) {
	t.Parallel()
	f := newRemoteFixture(t)
	f.record(t)
	f.put(t, probeRemote, "remote.block_target", `"128MiB"`)
	_, refused, err := settings.Read(t.Context(), f.st.Nodes(), remoteTable(), probeNode)
	if err != nil {
		t.Fatalf("read the remote sections: %v", err)
	}
	if got := slices.Sorted(maps.Keys(refused)); !slices.Equal(got, []string{"remote"}) {
		t.Fatalf("refused sections %v, want [remote]", got)
	}
	for _, n := range []string{"block_target", "134217728 bytes", "1048576 to 67108864 bytes"} {
		if !strings.Contains(refused["remote"].Error(), n) {
			t.Errorf("Read's refusal %q does not name %q", refused["remote"], n)
		}
	}
}
