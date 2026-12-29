package bootstrap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/pkg/keyprovider"
)

// passphrase is the passphrase of this file's key files.
const passphrase = "s3cr3t-pass"

// fileBase is the content every Load-based row starts from: a journal, and
// a kmip key for each role so a row refuses for the one fact it changes.
const fileBase = "journals:\n  - path: /j/1\n" +
	"keys:\n  protocol:\n    kind: kmip\n  storage:\n    kind: kmip\n"

// keyFiles returns two key files, each with its own key ID. Validate unwraps
// neither, so they are the weak kind, quick to make.
func keyFiles(t *testing.T) [2]string {
	t.Helper()

	var files [2]string

	dir := t.TempDir()

	for i := range files {
		raw, err := keyprovider.GenerateWeakKeyFile(passphrase)
		if err != nil {
			t.Fatalf("GenerateWeakKeyFile: %v", err)
		}

		files[i] = filepath.Join(dir, "k"+strconv.Itoa(i)+".key")

		if err := os.WriteFile(files[i], raw, 0o600); err != nil {
			t.Fatalf("write key file: %v", err)
		}
	}

	return files
}

// handBuilt returns a bootstrap whose every fact passes: both roles, a
// journal, kmip wrapping keys, loopback listeners.
func handBuilt() *Bootstrap {
	var b Bootstrap

	b.Node.Roles = []string{"protocol", "storage"}
	b.Journals = []Journal{{Path: "/j/1"}}
	b.Keys.Protocol.Kind = keyprovider.KindKMIP
	b.Keys.Storage.Kind = keyprovider.KindKMIP
	b.API.Listen = []string{"127.0.0.1:8080"}
	b.Metrics.Listen = "127.0.0.1:9091"
	b.Metadata.Backend = "badger"

	return &b
}

// localKeys sets both roles to the local key files named.
func localKeys(b *Bootstrap, protocol, storage string) *Bootstrap {
	b.Keys.Protocol.Kind = keyprovider.KindLocal
	b.Keys.Protocol.Local.File = protocol
	b.Keys.Storage.Kind = keyprovider.KindLocal
	b.Keys.Storage.Local.File = storage

	return b
}

// withStateDir names a state directory of its own after environ, so a
// row never checks the directory of the host that runs it. The first
// entry of a name wins, so a row naming its own keeps it.
func withStateDir(t *testing.T, environ []string) []string {
	t.Helper()

	return append(append([]string(nil), environ...), "STATE_DIRECTORY="+t.TempDir())
}

// factsErr runs the checks that read no key file, the directories the
// environ argument names included, and returns their report as an error, nil
// when they passed.
func factsErr(b *Bootstrap, environ []string, node uint32) error {
	var rep report

	b.validateFacts(&rep)
	b.validateDirs(lookupDirs(environ), node, &rep)

	if len(rep) == 0 {
		return nil
	}

	return rep.err()
}

// facts is factsErr after a state directory of its own, as the report's
// text, empty when it passed.
func facts(t *testing.T, b *Bootstrap, environ []string) string {
	t.Helper()

	if err := factsErr(b, withStateDir(t, environ), processUser()); err != nil {
		return err.Error()
	}

	return ""
}

// showReal validates b and returns the report as text, empty when it passed.
func showReal(t *testing.T, b *Bootstrap, environ []string) string {
	t.Helper()

	err := b.Validate(context.Background(), withStateDir(t, environ))
	if err == nil {
		return ""
	}

	return err.Error()
}

// loadsFile loads content from a file of its own and returns the bootstrap
// and the file's path.
func loadsFile(t *testing.T, content string, environ []string) (*Bootstrap, string) {
	t.Helper()

	path := writeFile(t, content)

	loaded, err := LoadWithSources(path, environ)
	if err != nil {
		t.Fatalf("load %q: %v", content, err)
	}

	return &loaded.Bootstrap, path
}

// Both roles are needed, compared as a set: one alone is refused, a role
// listed twice is refused, and both in any order is the only value accepted.
func TestValidateRoles(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		roles []string
		want  string
	}{
		{
			"storage alone",
			[]string{"storage"},
			"environment: node.roles: both roles are needed, \"protocol\" is missing",
		},
		{
			"protocol alone",
			[]string{"protocol"},
			"environment: node.roles: both roles are needed, \"storage\" is missing",
		},
		{
			"no role", nil,
			"environment: node.roles: both roles are needed, " +
				"\"protocol\" and \"storage\" are missing",
		},
		{
			"protocol twice",
			[]string{"protocol", "protocol"},
			"environment: node.roles: \"protocol\" is listed twice\n" +
				"environment: node.roles: both roles are needed, \"storage\" is missing",
		},
		{
			"storage twice beside protocol",
			[]string{"protocol", "storage", "storage"},
			"environment: node.roles: \"storage\" is listed twice",
		},
		{"both", []string{"protocol", "storage"}, ""},
		{"both, storage first", []string{"storage", "protocol"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b := handBuilt()
			b.Node.Roles = tc.roles

			if got := facts(t, b, nil); got != tc.want {
				t.Errorf("roles %v:\ngot:\n%s\nwant:\n%s", tc.roles, got, tc.want)
			}
		})
	}
}

// A key with no kind is refused for its role, and a local key with no file
// is refused naming the file; the other role is checked as well.
func TestValidateKeysNamed(t *testing.T) {
	t.Parallel()

	files := keyFiles(t)
	local := func(role, file string) string {
		return "  " + role + ":\n    kind: local\n    local:\n      file: " + file + "\n"
	}

	for _, tc := range []struct {
		name    string
		content string
		want    []string
	}{
		{
			"protocol's kind unset",
			"journals:\n  - path: /j/1\nkeys:\n" + local("storage", files[1]),
			[]string{"P: keys.protocol.kind: required"},
		},
		{
			"storage's kind unset",
			"journals:\n  - path: /j/1\nkeys:\n" + local("protocol", files[0]),
			[]string{"P: keys.storage.kind: required"},
		},
		{
			"both kinds unset",
			"journals:\n  - path: /j/1\n",
			[]string{"P: keys.protocol.kind: required", "P: keys.storage.kind: required"},
		},
		{
			"a local key with no file",
			"journals:\n  - path: /j/1\nkeys:\n  protocol:\n    kind: local\n" +
				local("storage", files[1]),
			[]string{"P: keys.protocol.local.file: required with local"},
		},
		{
			"a kmip key with no server CA",
			"journals:\n  - path: /j/1\nkeys:\n  protocol:\n    kind: kmip\n    kmip:\n" +
				"      endpoint: kms.example:5696\n      key_uid: k\n" +
				"      client_cert: /k/cert\n      client_key: /k/key\n" +
				local("storage", files[1]),
			[]string{"P: keys.protocol.kmip.server_ca: required with kmip"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b, path := loadsFile(t, tc.content, nil)

			got := showReal(t, b, nil)

			if want := wantReport(path, tc.want...); got != want {
				t.Errorf("keys named:\ngot:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// Two roles naming one key are refused whatever makes the two files one
// key: one file named twice, a byte copy, a symbolic link and a hard link to
// it. The keys are told apart by the ID their files record.
func TestValidateSameKeyByID(t *testing.T) {
	t.Parallel()

	files := keyFiles(t)
	dir := t.TempDir()

	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatalf("read key file: %v", err)
	}

	copied := filepath.Join(dir, "copy.key")
	if err := os.WriteFile(copied, raw, 0o600); err != nil {
		t.Fatalf("write the copy: %v", err)
	}

	link := filepath.Join(dir, "link.key")
	if err := os.Symlink(files[0], link); err != nil {
		t.Fatalf("link the key file: %v", err)
	}

	hard := filepath.Join(dir, "hard.key")
	if err := os.Link(files[0], hard); err != nil {
		t.Fatalf("hard link the key file: %v", err)
	}

	for _, tc := range []struct {
		name     string
		protocol string
		storage  string
		want     string
	}{
		{
			"one file named twice", files[0], files[0],
			"environment: keys.storage.kind: names the same key as keys.protocol",
		},
		{
			"a byte copy", files[0], copied,
			"environment: keys.storage.kind: names the same key as keys.protocol",
		},
		{
			"a link to it", files[0], link,
			"environment: keys.storage.kind: names the same key as keys.protocol",
		},
		{
			"a hard link to it", files[0], hard,
			"environment: keys.storage.kind: names the same key as keys.protocol",
		},
		{"two different keys", files[0], files[1], ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b := localKeys(handBuilt(), tc.protocol, tc.storage)

			if got := showReal(t, b, nil); got != tc.want {
				t.Errorf("same key:\ngot:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// Validate unwraps no key, so it needs no passphrase: with none, and with a
// wrong one in the environ given, two distinct key files pass.
func TestValidateNeedsNoPassphrase(t *testing.T) {
	t.Parallel()

	files := keyFiles(t)

	for _, environ := range [][]string{nil, {"DITTOFS_ENCRYPTION_PASSPHRASE=a-wrong-one"}} {
		b := localKeys(handBuilt(), files[0], files[1])

		if got := showReal(t, b, environ); got != "" {
			t.Errorf("environ %q: got a refusal:\n%s", environ, got)
		}
	}
}

// The listeners off loopback need the certificate and its key, loopback
// read as RFC 23 §5.3 reads it.
func TestValidateCertificate(t *testing.T) {
	t.Parallel()

	both := []string{
		"P: api.tls.cert_file: required, api.listen has an address off loopback",
		"P: api.tls.key_file: required, api.listen has an address off loopback",
	}
	metrics := []string{
		"P: api.tls.cert_file: required, metrics.listen has an address off loopback",
		"P: api.tls.key_file: required, metrics.listen has an address off loopback",
	}

	for _, tc := range []struct {
		name string
		yaml string
		want []string
	}{
		{"every interface on IPv4", "api:\n  listen: [\"0.0.0.0:8080\"]\n", both},
		{"every interface on IPv6", "api:\n  listen: [\"[::]:8080\"]\n", both},
		{"a private address", "api:\n  listen: [\"10.0.0.5:8080\"]\n", both},
		{
			"an IPv4-mapped address off loopback",
			"api:\n  listen: [\"[::ffff:10.0.0.5]:8080\"]\n", both,
		},
		{
			"loopback beside another address",
			"api:\n  listen: [\"127.0.0.1:8080\", \"0.0.0.0:8081\"]\n", both,
		},
		{"a metrics address off loopback", "metrics:\n  listen: \"0.0.0.0:9090\"\n", metrics},
		{
			"the certificate only",
			"api:\n  listen: [\"0.0.0.0:8080\"]\n  tls:\n    cert_file: /a/c\n",
			both[1:],
		},
		{
			"the key only",
			"api:\n  listen: [\"0.0.0.0:8080\"]\n  tls:\n    key_file: /a/k\n",
			both[:1],
		},
		{
			"both files",
			"api:\n  listen: [\"0.0.0.0:8080\"]\n  tls:\n    cert_file: /a/c\n    key_file: /a/k\n",
			nil,
		},
		{"loopback of IPv4", "api:\n  listen: [\"127.0.0.1:8080\"]\n", nil},
		{"another address of 127.0.0.0/8", "api:\n  listen: [\"127.0.0.2:8080\"]\n", nil},
		{"loopback of IPv6", "api:\n  listen: [\"[::1]:8080\"]\n", nil},
		{"an IPv4-mapped loopback", "api:\n  listen: [\"[::ffff:127.0.0.1]:8080\"]\n", nil},
		{"metrics off", "metrics:\n  listen: off\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b, path := loadsFile(t, tc.yaml+fileBase, nil)

			got := facts(t, b, nil)

			if want := wantReport(path, tc.want...); got != want {
				t.Errorf("certificate:\ngot:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// Load refuses a host name in api.listen with its own line, so it never
// reaches Validate through a load.
func TestValidateCertificateLoadRefusesHostName(t *testing.T) {
	t.Parallel()

	_, err := Load(writeFile(t, "api:\n  listen: [\"localhost:8080\"]\n"+fileBase), nil)

	if err == nil ||
		!strings.Contains(
			err.Error(),
			"api.listen: localhost:8080: the host is not an IP literal",
		) {
		t.Errorf("Load of a host name: got %v, want the host refusal", err)
	}
}

// A bootstrap built by hand can hold a host name, and localhost is not
// loopback to Validate: the certificate is required.
func TestValidateCertificateHostName(t *testing.T) {
	t.Parallel()

	b := handBuilt()
	b.API.Listen = []string{"localhost:8080"}

	const off = "required, api.listen has an address off loopback"

	const want = "environment: api.tls.cert_file: " + off + "\n" +
		"environment: api.tls.key_file: " + off

	if got := facts(t, b, nil); got != want {
		t.Errorf("a host name:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// The journals list and the FoundationDB cluster file are required in
// Validate, not in Load.
func TestValidateRequired(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		set  func(*Bootstrap)
		want string
	}{
		{
			"no journals",
			func(b *Bootstrap) {
				b.Journals = nil
			},
			"environment: journals: required",
		},
		{"foundationdb with no cluster file", func(b *Bootstrap) {
			b.Metadata.Backend = "foundationdb"
		}, "environment: metadata.foundationdb.cluster_file: " +
			"required with metadata.backend: foundationdb"},
		{"foundationdb with one", func(b *Bootstrap) {
			b.Metadata.Backend = "foundationdb"
			b.Metadata.FoundationDB.ClusterFile = "/f.cluster"
		}, ""},
		{"badger with none", func(*Bootstrap) {
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b := handBuilt()
			tc.set(b)

			if got := facts(t, b, nil); got != tc.want {
				t.Errorf("%s:\ngot:\n%s\nwant:\n%s", tc.name, got, tc.want)
			}
		})
	}
}

// A file with no journals loads: the rule is Validate's.
func TestLoadAllowsNoJournals(t *testing.T) {
	t.Parallel()

	_, err := Load(
		writeFile(t, "keys:\n  protocol:\n    kind: kmip\n  storage:\n    kind: kmip\n"),
		nil,
	)
	if err != nil {
		t.Errorf("Load of a file with no journals: %v", err)
	}
}

// Every refusal is a line of one error, sorted by where then key.
func TestValidateOneReport(t *testing.T) {
	t.Parallel()

	b := handBuilt()
	b.Node.Roles = []string{"storage"}
	b.Journals = nil
	b.API.Listen = []string{"0.0.0.0:8080"}

	const off = "required, api.listen has an address off loopback"

	const want = "environment: api.tls.cert_file: " + off + "\n" +
		"environment: api.tls.key_file: " + off + "\n" +
		"environment: journals: required\n" +
		"environment: node.roles: both roles are needed, \"protocol\" is missing"

	if got := facts(t, b, nil); got != want {
		t.Errorf("one report:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// A default api.socket past the socket-address limit is refused naming the
// key: the socket could never bind.
func TestValidateSocketPastLimit(t *testing.T) {
	t.Parallel()

	environ := []string{"RUNTIME_DIRECTORY=/" + strings.Repeat("r", 120)}

	loaded, err := LoadWithSources("", append(
		environ,
		"DITTOFS_JOURNALS=/j/1",
		"DITTOFS_KEYS_PROTOCOL_KIND=kmip",
		"DITTOFS_KEYS_STORAGE_KIND=kmip",
	))
	if err != nil {
		t.Fatalf("load with no file: %v", err)
	}

	want := "environment: api.socket: longer than " + strconv.Itoa(socketLimit) +
		" bytes, the socket address limit"

	if got := facts(t, &loaded.Bootstrap, environ); got != want {
		t.Errorf("a default socket past the limit:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// A state directory no variable names and no home gives is the temp
// directory's, which others may have written first: it is refused unless a
// variable names a directory. Not parallel: it clears the process's HOME.
func TestValidateRefusesUnnamedStateDir(t *testing.T) {
	t.Setenv("HOME", "")

	b := handBuilt()

	err := factsErr(b, nil, processUser())
	if err == nil || err.Error() != "environment: HOME: is not set" {
		t.Errorf("no variable names the state directory: got %v, want HOME is not set", err)
	}

	err = factsErr(b, []string{"HOME=/h"}, processUser())
	if err != nil {
		t.Errorf("HOME names the state directory: got %v, want no refusal", err)
	}
}

// The refusal of a key nobody set names the file the load read, and the
// environment when no file was read: a default file that is not there is
// not a place to look.
func TestValidateWhere(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	environ := []string{"HOME=" + home, "STATE_DIRECTORY=" + t.TempDir()}

	loaded, err := LoadWithSources("", environ)
	if err != nil {
		t.Fatalf("load with no default file: %v", err)
	}

	err = factsErr(&loaded.Bootstrap, environ, processUser())
	if err == nil || !strings.HasPrefix(err.Error(), "environment: journals: required") {
		t.Errorf("no default file: got %v, want lines of the environment", err)
	}

	dir := filepath.Join(home, ".config", "dittofs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("make the config directory: %v", err)
	}

	file := filepath.Join(dir, "config.yaml")
	content := []byte("node:\n  roles: [protocol, storage]\n")

	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatalf("write the default file: %v", err)
	}

	loaded, err = LoadWithSources("", environ)
	if err != nil {
		t.Fatalf("load with the default file: %v", err)
	}

	err = factsErr(&loaded.Bootstrap, environ, processUser())
	if err == nil || !strings.HasPrefix(err.Error(), file+": journals: required") {
		t.Errorf("an existing default file: got %v, want lines of %s", err, file)
	}

	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatalf("empty the default file: %v", err)
	}

	loaded, err = LoadWithSources("", environ)
	if err != nil {
		t.Fatalf("load with an empty default file: %v", err)
	}

	err = factsErr(&loaded.Bootstrap, environ, processUser())
	if err == nil || !strings.HasPrefix(err.Error(), file+": journals: required") {
		t.Errorf("an empty default file: got %v, want lines of %s", err, file)
	}
}

// A default socket of exactly the address limit binds and one byte more
// does not.
func TestValidateSocketLimitEdge(t *testing.T) {
	t.Parallel()

	const socketName = "/dfs.sock"

	for _, tc := range []struct {
		name string
		size int
		want string
	}{
		{"at the limit", socketLimit, ""},
		{"one past", socketLimit + 1, "environment: api.socket: longer than " +
			strconv.Itoa(socketLimit) + " bytes, the socket address limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			environ := []string{
				"RUNTIME_DIRECTORY=/" + strings.Repeat("r", tc.size-len(socketName)-1),
			}

			loaded, err := LoadWithSources("", append(environ,
				"DITTOFS_JOURNALS=/j/1",
				"DITTOFS_KEYS_PROTOCOL_KIND=kmip",
				"DITTOFS_KEYS_STORAGE_KIND=kmip",
			))
			if err != nil {
				t.Fatalf("load: %v", err)
			}

			if got := len(loaded.API.Socket); got != tc.size {
				t.Fatalf("default socket: %d bytes, want %d", got, tc.size)
			}

			if got := facts(t, &loaded.Bootstrap, environ); got != tc.want {
				t.Errorf("socket of %d bytes:\ngot:\n%s\nwant:\n%s", tc.size, got, tc.want)
			}
		})
	}
}

// A relative state directory reaches Validate through a bootstrap built by
// hand, and is refused naming the variable, not read as a missing one.
func TestValidateRelativeStateDir(t *testing.T) {
	t.Parallel()

	err := factsErr(handBuilt(), []string{"STATE_DIRECTORY=rel"}, processUser())

	const want = "environment: STATE_DIRECTORY: must be an absolute path"
	if err == nil || err.Error() != want {
		t.Errorf("a relative state directory: got %v, want %q", err, want)
	}
}

// A directory the host cannot report on is refused, not read as missing:
// the name holds a NUL, which no file system takes.
func TestValidateUnreadableStateDir(t *testing.T) {
	t.Parallel()

	environ := []string{"STATE_DIRECTORY=/s\x00x"}

	err := factsErr(handBuilt(), environ, processUser())

	const want = "environment: STATE_DIRECTORY: cannot be read"
	if err == nil || err.Error() != want {
		t.Errorf("an unreadable state directory: got %v, want %q", err, want)
	}
}

// A runtime directory the host cannot report on is refused naming its
// variable, with the state directory valid.
func TestValidateUnreadableRuntimeDir(t *testing.T) {
	t.Parallel()

	environ := []string{"RUNTIME_DIRECTORY=/r\x00x"}

	err := factsErr(handBuilt(), withStateDir(t, environ), processUser())

	const want = "environment: RUNTIME_DIRECTORY: cannot be read"
	if err == nil || err.Error() != want {
		t.Errorf("an unreadable runtime directory: got %v, want %q", err, want)
	}
}

// An address with no port is not loopback to Validate either: it cannot be
// told to be, and the certificate is required.
func TestValidateCertificateNoPort(t *testing.T) {
	t.Parallel()

	b := handBuilt()
	b.API.Listen = []string{"127.0.0.1"}

	const off = "required, api.listen has an address off loopback"

	const want = "environment: api.tls.cert_file: " + off + "\n" +
		"environment: api.tls.key_file: " + off

	if got := facts(t, b, nil); got != want {
		t.Errorf("an address with no port:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// kmipPaths names the three files a kmip key reads: a client certificate,
// its key, and a server CA that is the same self-signed certificate.
type kmipPaths struct{ cert, key, ca string }

// kmipPEMs writes a self-signed certificate and its key, the two PEM files
// a kmip key names, once per test.
func kmipPEMs(t *testing.T) kmipPaths {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kmip test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}

	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	p := kmipPaths{
		cert: filepath.Join(dir, "cert.pem"),
		key:  filepath.Join(dir, "key.pem"),
		ca:   filepath.Join(dir, "ca.pem"),
	}

	for path, block := range map[string]*pem.Block{
		p.cert: {Type: "CERTIFICATE", Bytes: der},
		p.key:  {Type: "EC PRIVATE KEY", Bytes: keyDER},
		p.ca:   {Type: "CERTIFICATE", Bytes: der},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return p
}

// kmipKey sets k to a kmip key at endpoint named uid, with the files of p.
func kmipKey(k *WrappingKey, p kmipPaths, endpoint, uid string) {
	k.Kind = keyprovider.KindKMIP
	k.KMIP.Endpoint = endpoint
	k.KMIP.KeyUID = uid
	k.KMIP.ClientCert = p.cert
	k.KMIP.ClientKey = p.key
	k.KMIP.ServerCA = p.ca
}

// ValidateKeys refuses a local key file that does not exist, unless the caller
// allows it. A missing file has no ID, so two roles at one missing path are
// one key, two paths are not, and one missing file never matches one that is
// there. Any other fault of a file that exists is refused either way.
func TestValidateKeysMissingFile(t *testing.T) {
	t.Parallel()

	files := keyFiles(t)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.key"), filepath.Join(dir, "second.key")

	const (
		same = "environment: keys.storage.kind: names the same key as keys.protocol"
		file = ".local.file: cannot be read: "
	)

	gone, notDir := file+syscall.ENOENT.Error(), file+syscall.ENOTDIR.Error()

	dangling := filepath.Join(dir, "dangling.key")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), dangling); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name              string
		protocol, storage string
		allowed, refused  string // with a missing file allowed, and not
	}{
		{
			"the protocol file missing", first, files[0],
			"", "environment: keys.protocol" + gone,
		},
		{
			"the storage file missing", files[0], first,
			"", "environment: keys.storage" + gone,
		},
		{
			"two missing files", first, second,
			"", "environment: keys.protocol" + gone + "\nenvironment: keys.storage" + gone,
		},
		{
			"one missing path twice", first, first,
			same, "environment: keys.protocol" + gone + "\nenvironment: keys.storage" + gone,
		},
		{
			"one missing path in two spellings", first, dir + "/./first.key",
			same, "environment: keys.protocol" + gone + "\nenvironment: keys.storage" + gone,
		},
		{"one key twice", files[0], files[0], same, same},
		{
			"a path below a file", files[1] + "/first.key", files[0],
			"environment: keys.protocol" + notDir, "environment: keys.protocol" + notDir,
		},
		{
			"a link to no file", dangling, files[0],
			"environment: keys.protocol" + gone, "environment: keys.protocol" + gone,
		},
		{
			"a directory", dir, files[0],
			"environment: keys.protocol.local.file: is not a regular file",
			"environment: keys.protocol.local.file: is not a regular file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b := localKeys(handBuilt(), tc.protocol, tc.storage)

			for allow, want := range map[bool]string{true: tc.allowed, false: tc.refused} {
				got := ""
				if err := b.ValidateKeys(allow); err != nil {
					got = err.Error()
				}

				if got != want {
					t.Errorf("ValidateKeys(%v):\ngot:\n%s\nwant:\n%s", allow, got, want)
				}
			}
		})
	}
}

// With a missing file allowed, the retired files of a role whose own file is
// missing are still told apart: its own path among them, in any spelling, and
// one retired key twice refuse, and another file that is missing passes.
func TestValidateKeysMissingFileRetired(t *testing.T) {
	t.Parallel()

	files := keyFiles(t)
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.key")

	const at = "environment: keys.protocol.local.retired_files: "

	for _, tc := range []struct {
		name    string
		retired []string
		want    string
	}{
		{"its own path", []string{missing}, at + "holds the current key"},
		{"its own path respelled", []string{dir + "/./missing.key"}, at + "holds the current key"},
		{"one key twice", []string{files[1], files[1]}, at + "holds one key twice"},
		{"another missing file and a key", []string{filepath.Join(dir, "gone.key"), files[1]}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b := localKeys(handBuilt(), missing, files[0])
			b.Keys.Protocol.Local.RetiredFiles = tc.retired

			got := ""
			if err := b.ValidateKeys(true); err != nil {
				got = err.Error()
			}

			if got != tc.want {
				t.Errorf("ValidateKeys(true):\ngot:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// ValidateKeys checks the keys and nothing else: a bootstrap Validate refuses
// for its roles passes when its keys are good.
func TestValidateKeysChecksOnlyTheKeys(t *testing.T) {
	t.Parallel()

	files := keyFiles(t)
	b := localKeys(handBuilt(), files[0], files[1])
	b.Node.Roles = []string{"storage"}

	if err := b.ValidateKeys(false); err != nil {
		t.Errorf("ValidateKeys over one role: %v, want no refusal", err)
	}

	if got := showReal(t, b, nil); !strings.Contains(got, "node.roles") {
		t.Errorf("Validate over one role: %q, want node.roles refused", got)
	}
}

// A kind Load would refuse, in a bootstrap built by hand, is refused by
// Validate too rather than taken as no key.
func TestValidateUnknownKind(t *testing.T) {
	t.Parallel()

	files := keyFiles(t)
	b := localKeys(handBuilt(), files[0], files[1])
	b.Keys.Protocol.Kind = "aws"

	const want = "environment: keys.protocol.kind: must be local or kmip"
	if got := showReal(t, b, nil); got != want {
		t.Errorf("Validate over kind aws:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// A local key file that cannot be read, is not a regular file, records no
// ID or is no key file refuses at the role's file key, with a fixed phrase,
// the system's cause after it when there is one, and not the path. Two
// missing files are two refusals, never one key.
func TestValidateKeyFileUnreadable(t *testing.T) {
	t.Parallel()

	files := keyFiles(t)
	dir := t.TempDir()

	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}

	block, _ := pem.Decode(raw)

	var body map[string]any
	if err := json.Unmarshal(block.Bytes, &body); err != nil {
		t.Fatal(err)
	}

	body["master_key_id"] = ""

	noID, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}

	write := func(name string, content []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	noIDFile := write("no-id.key", pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: noID}))
	garbage := write("garbage.key", []byte("not a key file"))
	missing := filepath.Join(dir, "missing.key")

	const at = "environment: keys.protocol.local.file: "

	gone := "cannot be read: " + syscall.ENOENT.Error()

	for _, tc := range []struct {
		name     string
		protocol string
		storage  string
		want     string
	}{
		{"a missing file", missing, files[1], at + gone},
		{"a directory", dir, files[1], at + "is not a regular file"},
		{"no master_key_id", noIDFile, files[1], at + "the key file is corrupt"},
		{"no key file", garbage, files[1], at + "the key file is corrupt"},
		{
			"both files missing", missing, missing,
			at + gone + "\nenvironment: keys.storage.local.file: " + gone,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b := localKeys(handBuilt(), tc.protocol, tc.storage)

			if got := showReal(t, b, nil); got != tc.want {
				t.Errorf("key file:\ngot:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// Each field a kmip key needs, left empty, refuses at its key, and two roles
// with nothing set are refused field by field, never as one key.
func TestValidateKmipFieldsRequired(t *testing.T) {
	t.Parallel()

	p := kmipPEMs(t)
	fields := []string{"endpoint", "key_uid", "client_cert", "client_key", "server_ca"}

	for _, field := range fields {
		t.Run(field, func(t *testing.T) {
			t.Parallel()

			b := handBuilt()
			kmipKey(&b.Keys.Protocol, p, "127.0.0.1:1", "a")
			kmipKey(&b.Keys.Storage, p, "127.0.0.1:1", "b")

			k := &b.Keys.Protocol.KMIP
			*map[string]*string{
				"endpoint": &k.Endpoint, "key_uid": &k.KeyUID, "client_cert": &k.ClientCert,
				"client_key": &k.ClientKey, "server_ca": &k.ServerCA,
			}[field] = ""

			want := "environment: keys.protocol.kmip." + field + ": required with kmip"
			if got := showReal(t, b, nil); got != want {
				t.Errorf("kmip with no %s:\ngot:\n%s\nwant:\n%s", field, got, want)
			}
		})
	}

	var want []string

	for _, role := range []string{"protocol", "storage"} {
		for _, field := range fields {
			want = append(want, "environment: keys."+role+".kmip."+field+": required with kmip")
		}
	}

	// The report sorts its lines.
	slices.Sort(want)

	if got, want := showReal(t, handBuilt(), nil), strings.Join(want, "\n"); got != want {
		t.Errorf("two kmip keys with nothing set:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// A kmip key is its key_uid at its endpoint: the same pair in both roles
// refuses, the same uid at two endpoints passes, and a local key whose ID is
// a kmip key's uid is another key. No server listens at the endpoints, so a
// pass also shows no server is called.
func TestValidateKmipByEndpointAndUID(t *testing.T) {
	t.Parallel()

	p := kmipPEMs(t)
	files := keyFiles(t)

	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}

	localID, err := keyfile.MasterKeyID(raw)
	if err != nil {
		t.Fatal(err)
	}

	same := "environment: keys.storage.kind: names the same key as keys.protocol"

	for _, tc := range []struct {
		name string
		set  func(b *Bootstrap)
		want string
	}{
		{"one uid at one endpoint", func(b *Bootstrap) {
			kmipKey(&b.Keys.Protocol, p, "127.0.0.1:1", "k")
			kmipKey(&b.Keys.Storage, p, "127.0.0.1:1", "k")
		}, same},
		{"one uid at two endpoints", func(b *Bootstrap) {
			kmipKey(&b.Keys.Protocol, p, "127.0.0.1:1", "k")
			kmipKey(&b.Keys.Storage, p, "127.0.0.1:2", "k")
		}, ""},
		{"two uids at one endpoint", func(b *Bootstrap) {
			kmipKey(&b.Keys.Protocol, p, "127.0.0.1:1", "k")
			kmipKey(&b.Keys.Storage, p, "127.0.0.1:1", "j")
		}, ""},
		{"a local ID that is a kmip uid", func(b *Bootstrap) {
			localKeys(b, files[0], "")
			kmipKey(&b.Keys.Storage, p, "127.0.0.1:1", localID)
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b := handBuilt()
			tc.set(b)

			if got := showReal(t, b, nil); got != tc.want {
				t.Errorf("kmip key:\ngot:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// Each file a kmip key names refuses at its key when missing or a
// directory, and a certificate that does not parse refuses the three files
// together, all without the path.
func TestValidateKmipNamedFiles(t *testing.T) {
	t.Parallel()

	p := kmipPEMs(t)
	dir := t.TempDir()
	garbage := filepath.Join(dir, "garbage.pem")

	if err := os.WriteFile(garbage, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}

	missing := filepath.Join(dir, "missing.pem")
	tlsLine := "environment: keys.protocol.kmip: " +
		"client_cert, client_key and server_ca make no TLS configuration"

	for _, tc := range []struct {
		field string
		path  string
		want  string
	}{
		{"client_cert", missing, "cannot be read: " + syscall.ENOENT.Error()},
		{"client_cert", dir, "is not a regular file"},
		{"client_key", missing, "cannot be read: " + syscall.ENOENT.Error()},
		{"client_key", dir, "is not a regular file"},
		{"server_ca", missing, "cannot be read: " + syscall.ENOENT.Error()},
		{"server_ca", dir, "is not a regular file"},
		{"client_cert", garbage, ""},
		{"server_ca", garbage, ""},
	} {
		t.Run(tc.field+" "+filepath.Base(tc.path), func(t *testing.T) {
			t.Parallel()

			b := handBuilt()
			kmipKey(&b.Keys.Protocol, p, "127.0.0.1:1", "a")
			kmipKey(&b.Keys.Storage, p, "127.0.0.1:1", "b")

			k := &b.Keys.Protocol.KMIP
			*map[string]*string{
				"client_cert": &k.ClientCert, "client_key": &k.ClientKey, "server_ca": &k.ServerCA,
			}[tc.field] = tc.path

			want := tlsLine
			if tc.want != "" {
				want = "environment: keys.protocol.kmip." + tc.field + ": " + tc.want
			}

			if got := showReal(t, b, nil); got != want {
				t.Errorf("kmip %s at %s:\ngot:\n%s\nwant:\n%s", tc.field, tc.path, got, want)
			}
		})
	}
}

// Retired keys are told apart by ID, as the start tells them: a retired
// copy of the current key refuses, two retired copies of one key refuse,
// and a retired file that cannot be read passes, since the start only warns.
// A kmip retired uid that is the current one refuses too.
func TestValidateRetiredByID(t *testing.T) {
	t.Parallel()

	files := keyFiles(t)
	other := keyFiles(t)
	p := kmipPEMs(t)
	dir := t.TempDir()

	copyOf := func(src, name string) string {
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}

		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	current := copyOf(files[0], "current-copy.key")
	retired := copyOf(other[1], "retired-copy.key")
	garbage := filepath.Join(dir, "garbage.key")

	if err := os.WriteFile(garbage, []byte("not a key file"), 0o600); err != nil {
		t.Fatal(err)
	}

	const local = "environment: keys.protocol.local.retired_files: "

	const kmipAt = "environment: keys.protocol.kmip.retired_key_uids: "

	for _, tc := range []struct {
		name string
		set  func(b *Bootstrap)
		want string
	}{
		{"a copy of the current key", func(b *Bootstrap) {
			b.Keys.Protocol.Local.RetiredFiles = []string{current}
		}, local + "holds the current key"},
		{"two copies of one retired key", func(b *Bootstrap) {
			b.Keys.Protocol.Local.RetiredFiles = []string{other[1], retired}
		}, local + "holds one key twice"},
		{"a retired file that cannot be read", func(b *Bootstrap) {
			missing := filepath.Join(dir, "missing.key")
			b.Keys.Protocol.Local.RetiredFiles = []string{missing, garbage, other[1]}
		}, ""},
		{"two retired files that are no key file", func(b *Bootstrap) {
			b.Keys.Protocol.Local.RetiredFiles = []string{garbage, garbage}
		}, ""},
		{"a kmip retired uid that is the current one", func(b *Bootstrap) {
			kmipKey(&b.Keys.Protocol, p, "127.0.0.1:1", "k")
			b.Keys.Protocol.KMIP.RetiredKeyUIDs = []string{"old", "k"}
		}, kmipAt + "holds the current key"},
		{"a kmip retired uid twice", func(b *Bootstrap) {
			kmipKey(&b.Keys.Protocol, p, "127.0.0.1:1", "k")
			b.Keys.Protocol.KMIP.RetiredKeyUIDs = []string{"old", "old"}
		}, kmipAt + "holds one key twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			b := localKeys(handBuilt(), files[0], files[1])
			tc.set(b)

			if got := showReal(t, b, nil); got != tc.want {
				t.Errorf("retired keys:\ngot:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
