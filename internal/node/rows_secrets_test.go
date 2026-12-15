package node_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jcmturner/gokrb5/v8/crypto"
	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/types"
	"golang.org/x/crypto/md4" //nolint:staticcheck // SA1019: NTLM's NT hash is MD4 by definition

	"github.com/cubbit/dittofs/cmd/dfs/commands"
	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/secrets"
)

// No secret leaves a node: an answer, an export, a log line, a metric or an
// audit record holds a secret's name or its reference, never its value, and a
// refusal names the field it refused, never the value the field held. The
// catch this row is built for: the API carries secrets inwards on every arm
// of a store credential, a password, a keytab, a join's or a rotation's
// password and a bind credential, the signing key rotates through it, and
// the TLS key comes from the bootstrap, so any of them printed by a mistake
// in a handler, a logger or the exporter spends the secret and corrupts the
// audit trail's own name.
//
// The full run drives every secret-bearing write the API takes, each with a
// canary generated at run time from random bytes, over a wired node whose
// logger is read at Debug level, and then reads the five places a value can
// reach: every answer the run got, the whole logger output, the metrics
// scrape, the dfs config show report and every audit record read through
// the API with no actor filter. One scan function reads all five, and a
// planted case per place proves the scan itself reads that place: a leak
// hidden from a scan that reads only some places would back a "no leak"
// report no one can trust.

// leakCanary is one secret of the run: a name every finding repeats, and
// every form the value can take in a place the run reads: as it came, as
// the base64 and hex spellings, and as the escaping a JSON document and a
// text log line write over it.
type leakCanary struct {
	name  string
	forms []string
}

// canaryOf is v's canary under name. Both raw text and raw bytes are
// scanned, since a place can hold either without escaping the value first,
// and so is the list of numbers a []byte prints as inside a struct logged
// with %v.
func canaryOf(name string, v []byte) leakCanary {
	j, _ := json.Marshal(string(v))

	forms := []string{
		string(v),
		base64.StdEncoding.EncodeToString(v),
		base64.RawStdEncoding.EncodeToString(v),
		base64.URLEncoding.EncodeToString(v),
		base64.RawURLEncoding.EncodeToString(v),
		hex.EncodeToString(v),
		strings.ToUpper(hex.EncodeToString(v)),
		strings.Trim(string(j), `"`),
		strings.Trim(strconv.Quote(string(v)), `"`),
		fmt.Sprintf("%v", v), // a []byte inside a struct logged with %v or %+v
	}

	// The escaping a query string or a form body writes: distinct from the raw
	// spelling for the binary canaries and for base64's "+", "/" and "=".
	if q := url.QueryEscape(string(v)); !slices.Contains(forms, q) {
		forms = append(forms, q)
	}

	return leakCanary{name: name, forms: forms}
}

// runnerTurns is how many seconds of the node's clock a run gives an operation's
// first pass to write its step: the runner takes every operation each second,
// so three turns leave room for one in flight, and more would age the run's own
// session token.
const runnerTurns = 3

// keytabCanary builds the keytab the run puts and the key its entry holds: one
// AES256 entry keyed from a password the run generated, so neither the file
// the PUT carries nor the key inside it is a value an earlier run left
// anywhere.
func keytabCanary(t *testing.T, password, name, realm string) (file, key []byte) {
	t.Helper()

	kt := keytab.New()
	if err := kt.AddEntry(name, realm, password, time.Unix(1, 0), 1,
		etypeID.AES256_CTS_HMAC_SHA1_96); err != nil {
		t.Fatal(err)
	}

	file, err := kt.Marshal()
	if err != nil {
		t.Fatal(err)
	}

	princ, _ := types.ParseSPNString(name) // returns no error, only the name and a realm

	k, _, err := crypto.GetKeyFromPassword(password, princ, realm,
		etypeID.AES256_CTS_HMAC_SHA1_96, types.PADataSequence{})
	if err != nil {
		t.Fatal(err)
	}

	// The key the canary stands for is the one sealed in the file the run
	// puts, as the NT hash canary is checked against a published hash.
	if !bytes.Contains(file, k.KeyValue) {
		t.Fatalf("the keytab built for %s does not hold the key derived from its password", name)
	}

	return file, k.KeyValue
}

// ntSealed fails unless the node holds, sealed, the NT hash of password as
// the current one of the user name: it reads the sealed value back with the
// protocol key and compares it to the NT hash the canary stands for.
func (s *sweep) ntSealed(t *testing.T, name, password string) {
	t.Helper()

	kp, err := keyprovider.NewProvider(t.Context(), keyprovider.Config{
		Kind: keyprovider.KindLocal, File: s.w.h.ProtocolKeyFile(),
	})
	if err != nil {
		t.Fatalf("open the protocol key: %v", err)
	}

	defer func() { _ = kp.Close() }()

	cp := s.w.h.Store().ControlPlane()

	p, err := secrets.New(cp, map[secrets.Role]keyprovider.KeyProvider{secrets.Protocol: kp})
	if err != nil {
		t.Fatalf("secret provider: %v", err)
	}

	u, found, err := cp.UserNamed(t.Context(), name)
	if err != nil || !found {
		t.Fatalf("user %s: found %v, %v", name, found, err)
	}

	got, err := p.Resolve(t.Context(), secrets.Protocol, entity.SecretNTHash,
		entity.UserSecretOwner(u.Principal.ID, entity.UserNTHashKey), u.NTHash)
	if err != nil {
		t.Fatalf("%s's NT hash: %v", name, err)
	}

	if want := ntCanary(name, password).forms[0]; string(got) != want {
		t.Fatalf("%s's sealed NT hash is not the NT hash of the password just set", name)
	}
}

// ntCanary is the NT hash of password, which the node stores beside the
// argon2id hash of a user that holds a UID spelling (identity.ntlm is on by
// default), in the spellings canaryOf covers. The argon2id hash is not a
// canary: it is salted, so no fixed string stands for it.
func ntCanary(name, password string) leakCanary {
	var units []byte
	for _, r := range password { // the passwords are ASCII hex
		units = append(units, byte(r), 0)
	}

	h := md4.New() // NTLM's NT hash is MD4 by definition
	_, _ = h.Write(units)
	sum := h.Sum(nil)

	return canaryOf(name, sum)
}

// rootKeyCanaries are the wrapping key named name: its file as it is on disk,
// and the master key the passphrase opens in it, under which the secrets of
// its role are sealed.
func rootKeyCanaries(t *testing.T, name, path string) []leakCanary {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	_, key, err := keyfile.Open(raw, os.Getenv("DITTOFS_ENCRYPTION_PASSPHRASE"))
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}

	return []leakCanary{canaryOf(name+"'s file", raw), canaryOf(name, key)}
}

// pin is one request the run made: what it was, and the whole answer it
// got, status, headers and body.
type pin struct {
	what string
	r    authReply
}

// leakPlaces are the five places the run reads once its writes are done,
// each every captured byte the place holds.
type leakPlaces struct {
	responses []pin
	logger    []byte
	metrics   []byte
	show      []byte
	audit     [][]byte
}

// scan finds every canary of cans in p, naming the place, the canary and
// the form the place holds it in. It is the one function the clean case and
// every planted case read the places through, so a place it skipped fails a
// planted case rather than passing unread.
func scan(p leakPlaces, cans []leakCanary) []string {
	var found []string

	// Each form is converted once per scan, not once per place.
	needles := make([][][]byte, len(cans))
	for i, c := range cans {
		for _, f := range c.forms {
			needles[i] = append(needles[i], []byte(f))
		}
	}

	hold := func(place string, body []byte) {
		for i, c := range cans {
			for j, f := range c.forms {
				if bytes.Contains(body, needles[i][j]) {
					found = append(found,
						fmt.Sprintf("%s holds %s, in the form %q", place, c.name, f))
				}
			}
		}
	}
	for _, r := range p.responses {
		place := fmt.Sprintf("the answers of %s", r.what)
		hold(place, r.r.body)

		// A header is as much a place a value leaves by as the body: every
		// name and every value is read, as one "name: value" line each.
		for name, values := range r.r.header {
			for _, v := range values {
				hold(place+" (header)", []byte(name+": "+v))
			}
		}
	}

	hold("the logger", p.logger)
	hold("the metrics scrape", p.metrics)
	hold("the config show output", p.show)

	for _, r := range p.audit {
		hold("the audit records", r)
	}

	return found
}

// sweep is one backend's full run: the wired node it runs on, its canaries,
// and every answer it kept.
type sweep struct {
	logged   *syncBuffer
	runs     chan struct{} // one value per turn the operation runner ended
	certPath string
	keyPath  string
	boot     bootstrap.Bootstrap

	w    *wired
	asks []pin

	// The canaries, generated at run time, never a real secret.
	userFirst, userSecond string
	wrongCurrent          string
	refusedNew            string
	machinePassword       string
	adminPassword         string
	bindValue             string
	storeBlob             string
	badBlob               string
	keytabFile            []byte
	apiToken              string
	apiTokenIdx           int

	// The session tokens the run's own sign-in and password change mint: each
	// is a bearer credential, meant to appear in the answer that mints it and
	// nowhere else. The harness's own admin, operator and viewer tokens are
	// mints too, but they are made inside newWiredThen, before any answer the
	// run keeps, so no answer is carved out for them.
	mints []mint

	cans []leakCanary
}

// mint is the session tokens one answer mints, and that answer's index.
type mint struct {
	index int
	cans  []leakCanary
}

// newSweep writes the run's TLS key, a real ecdsa P-256 key in PKCS 8 the
// node loads at Start even on a loopback listener, and generates every text
// canary from random bytes: no secret the run carries is a real one, and
// the only file any of them lands in is the TLS key's own.
func newSweep(t *testing.T) *sweep {
	t.Helper()

	s := &sweep{logged: &syncBuffer{}}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()

	s.keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(s.keyPath,
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"localhost"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature,
	}

	cert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}

	s.certPath = filepath.Join(dir, "cert.pem")
	if err := os.WriteFile(s.certPath,
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), 0o600); err != nil {
		t.Fatal(err)
	}

	body := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	tls := canaryOf("the tls key", der)
	// The PEM is one form a file's contents take, so the scan reads a line
	// of its body too, not only the encodings of the key itself.
	tls.forms = append(tls.forms, strings.SplitN(string(body), "\n", 3)[1])

	// The private scalar is the key's secret number: a log of the key's
	// fields would print it as a decimal or as hex, not as the DER.
	// Bytes pads to the curve's size, and a big.Int prints no leading zero, so
	// the canary is taken from the number.
	raw, err := key.Bytes()
	if err != nil {
		t.Fatal(err)
	}

	d := new(big.Int).SetBytes(raw)
	scalar := canaryOf("the tls key's private scalar", d.Bytes())
	scalar.forms = append(scalar.forms, d.String(), d.Text(16))

	text := func() string {
		b := make([]byte, 16)
		_, _ = rand.Read(b) // crypto/rand.Read never fails

		return hex.EncodeToString(b)
	}
	s.userFirst, s.userSecond, s.wrongCurrent, s.refusedNew = text(), text(), text(), text()
	s.machinePassword, s.adminPassword, s.bindValue = text(), text(), text()
	accessKey, storeKey := text(), text()
	s.storeBlob = `{"access_key_id":"` + accessKey + `","secret_access_key":"` + storeKey + `"}`
	s.badBlob = accessKey + ":a malformed secret"
	ktFile, ktKey := keytabCanary(t, text(), "cifs/nas.example", "AD.EXAMPLE")
	s.keytabFile = ktFile

	s.cans = []leakCanary{
		tls,
		scalar,
		canaryOf("the user's first password", []byte(s.userFirst)),
		canaryOf("the user's second password", []byte(s.userSecond)),
		ntCanary("the user's first NT hash", s.userFirst),
		ntCanary("the user's second NT hash", s.userSecond),
		canaryOf("the refused current password", []byte(s.wrongCurrent)),
		canaryOf("the refused new password", []byte(s.refusedNew)),
		canaryOf("the store credential", []byte(s.storeBlob)),
		canaryOf("the store credential's key", []byte(storeKey)),
		// decision: the credential's access key id has no canary of its own,
		// only the whole blob above holds it. It is the public half of an S3
		// credential, written in the clear in every signed request, so an answer
		// that names it leaks nothing a request does not already show. Give it
		// its own canary if a store kind ever treats the id as a secret.
		canaryOf("the malformed store credential", []byte(s.badBlob)),
		canaryOf("the machine password", []byte(s.machinePassword)),
		canaryOf("the administrator's password", []byte(s.adminPassword)),
		canaryOf("the bind credential's value", []byte(s.bindValue)),
		canaryOf("the keytab", ktFile),
		canaryOf("the keytab's key", ktKey),
	}

	return s
}

// build is the harness's build hook: it keeps the bootstrap the node was
// given, aims the API at the run's TLS key, and reads the whole logger at
// Debug level, since a secret can leave at any level and a handler kept at
// Info leaves the "whole logger output" not whole.
func (s *sweep) build(cfg node.Config) (*node.Node, error) {
	// The harness's own logger stays in the chain, so its guard that fails a
	// test on an exhausted budget keeps running beside the Debug capture.
	cfg.Logger = slog.New(slog.NewMultiHandler(cfg.Logger.Handler(),
		slog.NewTextHandler(s.logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	cfg.Bootstrap.API.TLS.CertFile = s.certPath
	cfg.Bootstrap.API.TLS.KeyFile = s.keyPath
	s.boot = cfg.Bootstrap

	return node.New(cfg)
}

// minted keeps the tokens the answer at index minted as canaries named by
// what, and the answer's index, the one place they are meant to appear in. A
// token the answer does not carry fails the run, so no canary stands for an
// empty string.
func (s *sweep) minted(t *testing.T, what string, index int, tk apiv1.Tokens) {
	t.Helper()

	if tk.Access == "" || tk.Refresh == "" {
		t.Fatalf("%s: the answer's tokens %+v, want both an access and a refresh token", what, tk)
	}

	s.mints = append(s.mints, mint{index: index, cans: []leakCanary{
		canaryOf(what+": the access token", []byte(tk.Access)),
		canaryOf(what+": the refresh token", []byte(tk.Refresh)),
	}})
}

// onceIn is empty when body holds c as it came exactly once and in no other
// spelling, and names what it found otherwise. A spelling that is the same
// string as the raw one is the raw one, not another.
func onceIn(body []byte, c leakCanary) string {
	if n := bytes.Count(body, []byte(c.forms[0])); n != 1 {
		return fmt.Sprintf("%d times as it came, want exactly one", n)
	}

	for _, f := range c.forms[1:] {
		if f != c.forms[0] && bytes.Contains(body, []byte(f)) {
			return fmt.Sprintf("also in the form %q", f)
		}
	}

	return ""
}

// refusedAs fails unless p's answer is a problem naming field and, when rule
// is set, the rule it refused by: a refusal names what it refused, which the
// status alone does not show.
func refusedAs(t *testing.T, p pin, field, rule string) {
	t.Helper()

	var pr apiv1.Problem
	decode(t, p.what, p, &pr)

	if pr.Field != field {
		t.Errorf("%s: the problem names the field %q, want %q", p.what, pr.Field, field)
	}

	if rule != "" && pr.Rule != rule {
		t.Errorf("%s: the problem names the rule %q, want %q", p.what, pr.Rule, rule)
	}
}

// withoutBody is p with the body of the answer at i emptied: it holds by
// design the value the scan then looks for everywhere else, that answer's
// own headers included.
func withoutBody(p leakPlaces, i int) leakPlaces {
	p.responses = slices.Clone(p.responses)
	p.responses[i].r.body = nil

	return p
}

// ask sends one request of the run as the account token names, and keeps
// what it answered. Every request the run makes goes through here, so the
// answers the scan reads are every answer the run got.
func (s *sweep) ask(t *testing.T, method, path, token string, body any, hdr ...string) pin {
	t.Helper()
	start := time.Now()

	r, err := s.w.try(t.Context(), method, path, token, body, hdr...)
	if err != nil {
		t.Fatalf("%s %s: %v, after %s", method, path, err, time.Since(start))
	}

	p := pin{what: method + " " + path, r: r}
	s.asks = append(s.asks, p)

	return p
}

// decode reads p's answer into v, failing on an answer that is not JSON.
func decode(t *testing.T, what string, p pin, v any) {
	t.Helper()

	if err := json.Unmarshal(p.r.body, v); err != nil {
		t.Fatalf("%s: the answer %s: %v", what, p.r.body, err)
	}
}

// idOf reads the ID p's answer carries.
func idOf(t *testing.T, r pin) string {
	t.Helper()

	var v struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(r.r.body, &v); err != nil || v.ID == "" {
		t.Fatalf("the answer %s: no ID (%v)", r.r.body, err)
	}

	return v.ID
}

// opOf is the operation ID p's answer names.
func opOf(t *testing.T, r pin) entity.OperationID {
	t.Helper()

	var op apiv1.Operation
	if err := json.Unmarshal(r.r.body, &op); err != nil || op.ID == "" {
		t.Fatalf("%s: the answer %s: no operation (%v)", r.what, r.r.body, err)
	}

	id, err := uuid.Parse(op.ID)
	if err != nil {
		t.Fatalf("%s: the operation ID %q: %v", r.what, op.ID, err)
	}

	return entity.OperationID(id)
}

// showOf runs dfs config show in process, over a YAML file built out of the
// bootstrap the node itself was built with: the report then shows the
// configuration the run actually ran, the TLS key's own path included. The
// file carries the bootstrap's api and metrics parts only, and the report
// prints paths and addresses, never a key's bytes, so today nothing of the
// bootstrap's other parts could reach it.
func showOf(t *testing.T, b bootstrap.Bootstrap) string {
	t.Helper()

	var doc strings.Builder
	fmt.Fprint(&doc, "api:\n")

	if len(b.API.Listen) > 0 {
		fmt.Fprint(&doc, "  listen:\n")

		for _, addr := range b.API.Listen {
			fmt.Fprintf(&doc, "    - %q\n", addr)
		}
	}

	fmt.Fprintf(&doc, "  tls:\n    cert_file: %q\n    key_file: %q\n",
		b.API.TLS.CertFile, b.API.TLS.KeyFile)

	if b.Metrics.Listen != "" {
		fmt.Fprintf(&doc, "metrics:\n  listen: %q\n", b.Metrics.Listen)
	}

	path := filepath.Join(t.TempDir(), "bootstrap.yaml")
	if err := os.WriteFile(path, []byte(doc.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	root := commands.NewRoot()
	root.SetOut(&out)
	root.SetArgs([]string{"config", "show", "--config", path})

	if err := root.Execute(); err != nil {
		t.Fatalf("dfs config show --config %s: %v", path, err)
	}

	return out.String()
}

// knownContent fails unless each place holds what a real run leaves in it,
// so the scan read the place and not empty bytes: the addresses Start logs,
// the series the exporter answers, the key file's path in the show report, and
// the audit records of two of the run's writes, a password's setting and an
// operation's start, standing for the rest. The known-content assertions run
// in every planted case too, so a planted canary in an empty capture fails
// them.
func (s *sweep) knownContent(t *testing.T, p leakPlaces) {
	t.Helper()

	api, met := s.w.h.Node().Addrs()
	for name, addr := range map[string]string{"api": api, "metrics": met} {
		if !bytes.Contains(p.logger, []byte(name+"="+addr)) {
			t.Errorf("the logger after Start: %s=%s missing from it", name, addr)
		}
	}

	// A header is read when the answers' Content-Type is among what the scan
	// holds: every answer of the API carries one.
	typed := 0

	for _, r := range p.responses {
		if strings.Contains(r.r.header.Get("Content-Type"), "json") {
			typed++
		}
	}

	if typed == 0 {
		t.Errorf("the answers' headers: no Content-Type json among the %d answers",
			len(p.responses))
	}

	if !strings.Contains(string(p.metrics), "dittofs_audit_records_total") {
		t.Errorf("the metrics scrape: dittofs_audit_records_total missing from %s",
			p.metrics)
	}

	if !strings.Contains(string(p.show), s.boot.API.TLS.KeyFile) {
		t.Errorf("the config show output: %s missing from %s",
			s.boot.API.TLS.KeyFile, p.show)
	}

	found := func(sub string) bool {
		for _, rec := range p.audit {
			if bytes.Contains(rec, []byte(sub)) {
				return true
			}
		}

		return false
	}
	for _, want := range []string{"set-password", ":rotate-signing-key"} {
		if !found(want) {
			t.Errorf("the audit records: %q missing from all of them", want)
		}
	}
}

// TestRowNoSecretOutOfAFullRun is the whole run: every secret-bearing write
// the API takes, each answered, committed or refused as the node answers
// it, then the five places read and scanned.
func TestRowNoSecretOutOfAFullRun(t *testing.T) {
	onBackends(t, sweepRow)
}

// sweepRow starts the node the canaries need, drives the run's writes,
// reads the five places, and proves the scan reads each of them.
func sweepRow(t *testing.T, memory bool) {
	s := newSweep(t)
	s.runs = make(chan struct{}, 1)

	// The NT hash canary is checked against the published NT hash of
	// "password", so a canary that stood for no real hash fails here.
	if nt := ntCanary("the known password", "password"); !slices.Contains(
		nt.forms, "8846f7eaee8fb117ad06bdd830b7586c") {
		t.Fatalf("the NT hash canary of \"password\": %q, want the published hash", nt.forms)
	}

	// A red run explains itself with what the node actually said: the whole
	// logger output at Debug is printed on failure, a failure while the node
	// starts included. The run's canaries are random, except the signing keys,
	// the TLS key's and the two root keys, which only the test binary's own
	// throwaway installations and key files hold.
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the whole logger output:\n%s", s.logged.String())
		}
	})
	w := newWiredThen(t, memory, s.build, func(h *nodetest.Harness) {
		// The operation runner reports each turn it ends, so a wait below is
		// for the runner's own turn and never for a stretch of time.
		h.Node().OnRunnerTurn(func(context.Context) {
			select {
			case s.runs <- struct{}{}:
			default:
			}
		})
	})
	s.w = w
	s.cans = append(s.cans, rootKeyCanaries(t, "the storage key", w.h.StorageKeyFile())...)
	s.cans = append(s.cans, rootKeyCanaries(t, "the protocol key", w.h.ProtocolKeyFile())...)
	a := w.admin
	expect := func(p pin, status int, what string) {
		t.Helper()

		if p.r.status != status {
			t.Fatalf("%s: answered %d %s, want %d", what, p.r.status, p.r.body, status)
		}
	}

	// The signing key before the run rotates it: the node's own, read from
	// its memory, so the scan covers the value the rotation replaces.
	before, err := w.h.Node().Tokens().SigningKey(t.Context())
	if err != nil {
		t.Fatalf("the signing key: %v", err)
	}

	// One user's password: the create takes none, so the run sets it, signs
	// in with it, and changes it. The viewer role is the least that may call
	// its own password's routes. The user holds a UID, so each password the
	// node seals comes with its NT hash (identity.ntlm is on by default),
	// and the run proves the node holds it: a canary of a value the node
	// never makes could not fail.
	uid := uint32(4242)
	r := s.ask(t, http.MethodPost, "/api/v1/users", a.token,
		map[string]any{"spec": apiv1.UserSpec{Name: "erin", Role: apiv1.RoleViewer, UID: &uid}},
		idemKey()...)
	expect(r, http.StatusCreated, "POST /api/v1/users")
	erin := "/api/v1/users/" + idOf(t, r)

	r = s.ask(
		t,
		http.MethodPost,
		erin+":set-password",
		a.token,
		apiv1.SetPassword{Password: s.userFirst},
	)
	expect(r, http.StatusOK, "POST "+erin+":set-password")
	s.ntSealed(t, "erin", s.userFirst)

	r = s.ask(
		t,
		http.MethodPost,
		"/api/v1/auth/sign-in",
		"",
		apiv1.SignIn{Name: "erin", Password: s.userFirst},
	)
	expect(r, http.StatusOK, "the user's sign-in")

	var erinTokens apiv1.Tokens
	decode(t, "the user's sign-in", r, &erinTokens)
	s.minted(t, "erin's sign-in", len(s.asks)-1, erinTokens)

	r = s.ask(t, http.MethodPost, "/api/v1/auth/password", erinTokens.Access,
		apiv1.PasswordChange{Current: s.userFirst, New: s.userSecond})
	expect(r, http.StatusOK, "the user's password change")

	var changed apiv1.Tokens
	decode(t, "the user's password change", r, &changed)
	s.minted(t, "erin's password change", len(s.asks)-1, changed)
	s.ntSealed(t, "erin", s.userSecond)

	// The read arm of a user holding sealed values: the answer names no value.
	r = s.ask(t, http.MethodGet, erin, a.token, nil)
	expect(r, http.StatusOK, "GET "+erin)

	// The refusal arm: a wrong current password crosses the API and is
	// refused, never echoed. The change above moved the account's
	// not-before, so only the tokens it minted still reach the password check.
	r = s.ask(t, http.MethodPost, "/api/v1/auth/password", changed.Access,
		apiv1.PasswordChange{Current: s.wrongCurrent, New: s.refusedNew})
	expect(r, http.StatusUnauthorized, "the refused password change")

	// A store's create carries its credential, sealed on the spot: 201, the
	// answer holding the credential's reference and first version only.
	r = s.ask(t, http.MethodPost, "/api/v1/stores", a.token, map[string]any{"spec": apiv1.StoreSpec{
		Settings: map[string]json.RawMessage{
			"remote.endpoint":  json.RawMessage(`"https://s3.example"`),
			"remote.bucket":    json.RawMessage(`"bucket"`),
			"remote.materials": json.RawMessage(`{"key_file":"/etc/dittofs/master.key"}`),
		},
		Credential: &apiv1.StoreCredential{Value: []byte(s.storeBlob)},
	}})
	expect(r, http.StatusCreated, "POST /api/v1/stores")

	var store apiv1.Store
	decode(t, "POST /api/v1/stores", r, &store)

	if store.Spec.Credential == nil || store.Spec.Credential.Ref == "" ||
		store.Spec.Credential.Version != 1 {
		t.Fatalf("POST /api/v1/stores: the answer's credential %+v, "+
			"want its reference and its first version", store.Spec.Credential)
	}

	storePath := "/api/v1/stores/" + store.ID
	cred := storePath + "/credential"

	// A secret-bearing put over the credential's own route: a malformed
	// value is refused first, 400, naming spec.value; the JSON object
	// crosses and meets the capability check, not built, refused 409.
	// Neither refusal echoes the value the request carried. The route has
	// no read of its own, and the credential the create wrote is at its
	// first version, the condition both writes below name.
	r = s.ask(t, http.MethodPut, cred, a.token,
		map[string]any{"spec": apiv1.CredentialSpec{Value: []byte(s.badBlob)}},
		append([]string{"If-Match", `"1"`}, idemKey()...)...)
	expect(r, http.StatusBadRequest, "the malformed credential put")
	refusedAs(t, r, "spec.value", "")
	r = s.ask(t, http.MethodPut, cred, a.token,
		map[string]any{"spec": apiv1.CredentialSpec{Value: []byte(s.storeBlob)}},
		append([]string{"If-Match", `"1"`}, idemKey()...)...)
	expect(r, http.StatusConflict, "the credential put over the store's check")

	// The credential's removal runs once, to cover the route's answer too.
	// The production remote section makes the credential a required key of a
	// live section in use, so the removal is refused, naming the rule, and
	// the refusal is the answer the scan reads: a committed removal needs a
	// store the current build cannot make, as its writes all meet the same
	// capability check.
	r = s.ask(t, http.MethodDelete, cred, a.token, nil,
		append([]string{"If-Match", `"1"`}, idemKey()...)...)
	expect(r, http.StatusBadRequest, "DELETE "+cred)
	refusedAs(t, r, "remote.credential", "required and has no value")

	// A patch that names the credential as a setting is refused before any
	// secret crosses, and one that names spec.credential seals the value
	// and then meets the same capability check.
	for _, tc := range []struct {
		what   string
		body   any
		status int
		field  string
	}{
		{"the patch of the credential as a setting", map[string]any{"spec": map[string]any{
			"settings": map[string]any{"remote.credential": s.storeBlob},
		}}, http.StatusBadRequest, "spec.settings.remote.credential"},
		{"the patch of spec.credential", map[string]any{"spec": apiv1.StoreSpec{
			Credential: &apiv1.StoreCredential{Value: []byte(s.storeBlob)},
		}}, http.StatusConflict, ""},
	} {
		cur := s.ask(t, http.MethodGet, storePath, a.token, nil)
		expect(cur, http.StatusOK, "GET "+storePath)
		r = s.ask(t, http.MethodPatch, storePath, a.token, tc.body,
			append([]string{"If-Match", cur.r.header.Get("ETag")}, idemKey()...)...)
		expect(r, tc.status, tc.what)

		if tc.field != "" {
			refusedAs(t, r, tc.field, "")
		}
	}

	// The installation's keytab: a put commits its sealed bytes, and its
	// removal runs once, to cover the route's answer too.
	r = s.ask(t, http.MethodPut, "/api/v1/installation/keytab", a.token,
		map[string]any{"spec": map[string]any{
			"value": base64.StdEncoding.EncodeToString(s.keytabFile),
		}}, "If-None-Match", "*")
	expect(r, http.StatusOK, "PUT /api/v1/installation/keytab")
	r = s.ask(t, http.MethodDelete, "/api/v1/installation/keytab", a.token, nil,
		append([]string{"If-Match", r.r.header.Get("ETag")}, idemKey()...)...)
	expect(r, http.StatusOK, "DELETE /api/v1/installation/keytab")

	// The identities join over the directory the run declares, so the
	// joins and the rotations below carry and leave real passwords. An
	// address nothing listens on ends them by itself.
	for _, kv := range []struct {
		key, value string
	}{
		{"identity.directory.address", `"ldaps://127.0.0.1:1"`},
		{"identity.directory.base", `"ou=people,dc=corp,dc=example"`},
		{"identity.directory.bind_name", `"corp\\svc-join"`},
		{"identity.directory.netbios_domain", `"CORP"`},
		{"identity.directory.realm", `"CORP.EXAMPLE"`},
	} {
		r = s.ask(t, http.MethodPut, "/api/v1/settings/"+kv.key, a.token,
			json.RawMessage(`{"spec":{"value":`+kv.value+`}}`),
			append([]string{"If-None-Match", "*"}, idemKey()...)...)
		expect(r, http.StatusOK, "PUT /api/v1/settings/"+kv.key)
	}

	caughtUp(t, w.h)

	// The bind credential is a live key written as its raw value: the
	// answer names its sealed reference, never the value itself.
	r = s.ask(t, http.MethodPut, "/api/v1/settings/identity.directory.bind_credential",
		a.token, json.RawMessage(`{"spec":{"value":`+strconv.Quote(s.bindValue)+`}}`),
		append([]string{"If-None-Match", "*"}, idemKey()...)...)
	expect(r, http.StatusOK, "PUT /api/v1/settings/identity.directory.bind_credential")

	var bind apiv1.Setting
	decode(t, "the bind credential's write", r, &bind)

	// The read arm of the sealed setting: the same reference, never the value.
	r = s.ask(t, http.MethodGet, "/api/v1/settings/identity.directory.bind_credential",
		a.token, nil)
	expect(r, http.StatusOK, "GET /api/v1/settings/identity.directory.bind_credential")

	var bindRef apiv1.SecretRef
	if err := json.Unmarshal(bind.Spec.Value, &bindRef); err != nil || bindRef.Ref == "" {
		t.Fatalf("the bind credential's write: the answer's value %s, want its sealed reference",
			bind.Spec.Value)
	}

	// The long operations below follow the routesweep row's way with this
	// harness, as their natural end is out of the run's reach: each join and
	// the machine password's rotation pin a domain controller of the realm
	// the run declares, which no lab answers, so each end retries for an
	// hour of the node's own clock, and the signing key's rotation ends
	// over fifteen minutes of it, past the life of a token. A session is
	// minted at the store's clock and expires at the node's, so no later
	// sign-in survives that much of a gap: the run keeps its first token,
	// starts every operation, lets a pass run what the operation meets, and
	// ends it through the store, as a node with no directory leaves it, the
	// rotation excepted, whose first pass switches the key and whose end
	// the run leaves waiting. The passwords crossed the API, what each
	// operation logged, answered and recorded on the way is captured and
	// scanned, its step and error included.
	op := func(id entity.OperationID) pin {
		path := "/api/v1/operations/" + uuid.UUID(id).String()
		p := s.ask(t, http.MethodGet, path, a.token, nil)
		expect(p, http.StatusOK, "GET "+path)

		return p
	}

	// The signing key's rotation runs before the joins, as it needs no
	// directory, and its first pass seals the key's next version and
	// switches signing to it: the run reads the key it now holds and keeps
	// both as canaries. The operation itself waits out the old versions'
	// retention and the run leaves it running, whatever it later meets.
	r = s.ask(t, http.MethodPost, "/api/v1/installation:rotate-signing-key",
		a.token, nil, idemKey()...)
	expect(r, http.StatusAccepted, "the signing key rotation")
	signingID := opOf(t, r)
	op(signingID)
	// The key is switched by the operation runner, so the wait is for the
	// runner's own turn to end, as in failed() below, never for a reconcile
	// pass or a stretch of time.
	var after []byte

	for range runnerTurns {
		select {
		case <-s.runs:
		default:
		}

		w.h.Clock().Advance(time.Second)

		select {
		case <-s.runs:
		case <-time.After(10 * time.Second):
			t.Fatal("the signing key rotation: no runner turn within 10 s")
		}

		key, err := w.h.Node().Tokens().SigningKey(t.Context())
		if err != nil {
			t.Fatalf("the signing key after the rotation's first pass: %v", err)
		}

		if !bytes.Equal(before, key) {
			after = key
			break
		}
	}

	if after == nil {
		t.Fatalf("the signing key rotation: the key never switched in %d runner turns",
			runnerTurns)
	}

	s.cans = append(s.cans, canaryOf("the signing key before", before),
		canaryOf("the signing key after", after))

	// Each of the three directory-bound operations is started, given passes
	// for whatever its step meets, ended through the store once the record
	// holds what the passes wrote and nothing more is coming, and read back
	// over the API, step and error included.
	failed := func(id entity.OperationID) {
		oid := uuid.UUID(id).String()
		read := func() entity.Operation {
			t.Helper()

			rec, found, err := w.h.Store().ControlPlane().Operation(t.Context(), id)
			if err != nil || !found {
				t.Fatalf("read operation %s: found %v, %v", oid, found, err)
			}

			return rec
		}
		// A turn of the node's clock releases the runner's pass over the
		// operation, which writes what its step learned into the record, or
		// ends the operation by itself before any step, as the machine
		// password's rotation does, refused on an installation that never
		// joined. The wait is for the runner's turn to end, never for a stretch
		// of time, and the clock moves a second only when that turn left the
		// record as it was. A few turns without the record moving fail the
		// test, so an operation whose step never ran cannot pass unread. The
		// store's end below rereads and retries when the runner wrote first.
		at := read().Generation

		for range runnerTurns {
			select {
			case <-s.runs:
			default:
			}

			w.h.Clock().Advance(time.Second)

			select {
			case <-s.runs:
			case <-time.After(10 * time.Second):
				t.Fatalf("operation %s: no runner turn within 10 s", oid)
			}

			if rec := read(); rec.State.Ended() || rec.Generation != at {
				break
			}
		}

		if rec := read(); !rec.State.Ended() && rec.Generation == at {
			t.Fatalf("operation %s: no pass wrote its step in %d turns", oid, runnerTurns)
		}

		if !read().State.Ended() {
			w.endOperation(t, oid, entity.OpFailed)
		}

		op(id)
	}
	r = s.ask(t, http.MethodPost, "/api/v1/installation:join-domain", a.token,
		apiv1.JoinDomain{
			Spec:       apiv1.JoinDomainSpec{Mode: apiv1.JoinOffline, Account: "DFS$"},
			Credential: apiv1.JoinCredential{Password: []byte(s.machinePassword)},
		})
	expect(r, http.StatusAccepted, "the offline join")
	offlineID := opOf(t, r)
	failed(offlineID)

	r = s.ask(t, http.MethodPost, "/api/v1/installation:join-domain", a.token,
		apiv1.JoinDomain{
			Spec: apiv1.JoinDomainSpec{
				Mode:        apiv1.JoinOnline,
				Account:     "DFS",
				DNSHostName: "dfs.corp.example",
			},
			Credential: apiv1.JoinCredential{
				User:     "Administrator@CORP.EXAMPLE",
				Password: []byte(s.adminPassword),
			},
		})
	expect(r, http.StatusAccepted, "the online join")
	onlineID := opOf(t, r)
	failed(onlineID)

	// The machine password's rotation carries a sealed new password to the
	// same unreachable directory.
	r = s.ask(t, http.MethodPost, "/api/v1/installation:rotate-machine-password",
		a.token, nil, idemKey()...)
	expect(r, http.StatusAccepted, "the machine password rotation")
	machineID := opOf(t, r)
	failed(machineID)

	// One API token: the creation answer is the one place its value is
	// meant to appear, counted below.
	r = s.ask(t, http.MethodPost,
		"/api/v1/users/"+uuid.UUID(a.p.ID).String()+"/api-tokens", a.token,
		apiv1.APITokenSpec{Expires: w.h.Clock().Now().Add(time.Hour)})
	expect(r, http.StatusOK, "POST /api-tokens")

	var tok apiv1.APIToken
	decode(t, "POST /api-tokens", r, &tok)
	s.apiToken, s.apiTokenIdx = tok.Status.Token, len(s.asks)-1
	// The token the answer carries must be a working credential, not a
	// string the canary was made from.
	r = s.ask(t, http.MethodGet,
		"/api/v1/users/"+uuid.UUID(a.p.ID).String()+"/api-tokens", tok.Status.Token, nil)
	expect(r, http.StatusOK, "GET /api-tokens with the token")

	// The five places, read after every write: the answers are already kept,
	// the audit is read whole with no actor filter, so no record the run
	// produced can hide behind a filter.
	r = s.ask(t, http.MethodGet, "/api/v1/audit?limit=500", a.token, nil)
	expect(r, http.StatusOK, "GET /api/v1/audit")

	var page apiv1.Page[apiv1.AuditRecord]
	decode(t, "GET /api/v1/audit", r, &page)

	if page.Next != "" {
		t.Fatalf("GET /api/v1/audit: %d records then cursor %s, want the whole audit at once",
			len(page.Items), page.Next)
	}

	// An admission refusal answers the same 401 as a wrong current password,
	// so the refused record on erin's account is what shows the password was
	// checked.
	if !slices.ContainsFunc(page.Items, func(rec apiv1.AuditRecord) bool {
		return rec.Outcome == "refused: "+string(apiv1.CodeUnauthenticated) &&
			"/api/v1/users/"+rec.Target.ID == erin
	}) {
		t.Fatalf("the audit records: no refused password change on %s", erin)
	}

	audit := make([][]byte, len(page.Items))
	for i, rec := range page.Items {
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("the audit record %d: %v", i, err)
		}

		audit[i] = b
	}

	_, met := w.h.Node().Addrs()

	resp, err := (&http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}).Get("http://" + met + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}

	metrics, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if err != nil {
		t.Fatalf("read GET /metrics: %v", err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics: answered %d %s, want 200", resp.StatusCode, metrics)
	}

	// The node is still running, so what it logs after this point, on later
	// passes and at shutdown, is not scanned.
	p := leakPlaces{
		responses: s.asks,
		logger:    []byte(s.logged.String()),
		metrics:   metrics,
		show:      []byte(showOf(t, s.boot)),
		audit:     audit,
	}
	// The number of requests the run sends, asserted once and fatally here, so
	// one ask added or removed fails this line and not every planted case.
	const asked = 34
	if len(p.responses) != asked {
		t.Fatalf("the run captured %d answers, want the %d requests it sent",
			len(p.responses), asked)
	}

	s.knownContent(t, p)

	if found := scan(p, s.cans); len(found) != 0 {
		t.Errorf("a value left the node: %s", strings.Join(found, "; "))
	}

	if len(p.responses) == 0 || len(p.audit) == 0 {
		t.Fatalf("the run captured %d answers and %d audit records, want both to plant in",
			len(p.responses), len(p.audit))
	}

	// The token is meant to appear once, in its creation answer: that answer
	// is taken out of a copy of the places, and the same scan, every
	// spelling in every place, must find the token nowhere else.
	tokenCan := canaryOf("the API token", []byte(s.apiToken))
	if bad := onceIn(s.asks[s.apiTokenIdx].r.body, tokenCan); bad != "" {
		t.Errorf("the API token in its creation answer: %s", bad)
	}

	if found := scan(withoutBody(p, s.apiTokenIdx), []leakCanary{tokenCan}); len(found) != 0 {
		t.Errorf("the API token left its creation answer: %s", strings.Join(found, "; "))
	}

	// The session tokens: the harness's admin, operator and viewer tokens
	// everywhere, and each of the run's own mints everywhere but the body of
	// the answer that mints it. That each mint is in its answer is checked
	// below, and erin's access tokens are working credentials: they sign her
	// password change and its refusal.
	harnessCans := []leakCanary{
		canaryOf("the administrator's session token", []byte(a.token)),
		canaryOf("the operator's session token", []byte(w.operator.token)),
		canaryOf("the viewer's session token", []byte(w.viewer.token)),
	}
	if found := scan(p, harnessCans); len(found) != 0 {
		t.Errorf("a harness session token left the node: %s", strings.Join(found, "; "))
	}

	for _, m := range s.mints {
		for _, c := range m.cans {
			if bad := onceIn(s.asks[m.index].r.body, c); bad != "" {
				t.Errorf("%s in its answer: %s", c.name, bad)
			}
		}

		if found := scan(withoutBody(p, m.index), m.cans); len(found) != 0 {
			t.Errorf("a session token left the answer that mints it: %s",
				strings.Join(found, "; "))
		}
	}

	// The planted cases: one form of one canary spliced into one place of a
	// copy of the captures, at every item of a place that holds several, so
	// each scan must name that place or the scan itself reads past it.
	needle := base64.StdEncoding.EncodeToString([]byte(s.storeBlob))

	type planted struct {
		name  string
		want  string
		plant func(p leakPlaces, n []byte) leakPlaces
	}

	cases := []planted{
		{"logger", "the logger", func(p leakPlaces, n []byte) leakPlaces {
			p.logger = append(slices.Clone(p.logger), n...)
			return p
		}},
		{"metrics", "the metrics scrape", func(p leakPlaces, n []byte) leakPlaces {
			p.metrics = append(slices.Clone(p.metrics), n...)
			return p
		}},
		{"config-show", "the config show output", func(p leakPlaces, n []byte) leakPlaces {
			p.show = append(slices.Clone(p.show), n...)
			return p
		}},
	}
	for i := range p.responses {
		cases = append(cases, planted{
			fmt.Sprintf("responses/%d", i), "the answers of " + p.responses[i].what + " holds",
			func(p leakPlaces, n []byte) leakPlaces {
				p.responses = slices.Clone(p.responses)
				p.responses[i].r.body = append(slices.Clone(p.responses[i].r.body), n...)

				return p
			},
		})
	}

	for i := range p.responses {
		cases = append(cases, planted{
			fmt.Sprintf(
				"responses/%d/header",
				i,
			), "the answers of " + p.responses[i].what + " (header)",
			func(p leakPlaces, n []byte) leakPlaces {
				p.responses = slices.Clone(p.responses)
				h := p.responses[i].r.header.Clone()
				h.Set("X-Planted", string(n))
				p.responses[i].r.header = h

				return p
			},
		})
	}

	for i := range p.audit {
		cases = append(cases, planted{
			fmt.Sprintf("audit/%d", i), "the audit records",
			func(p leakPlaces, n []byte) leakPlaces {
				p.audit = slices.Clone(p.audit)
				p.audit[i] = append(slices.Clone(p.audit[i]), n...)

				return p
			},
		})
	}

	for _, place := range cases {
		t.Run("planted/"+place.name, func(t *testing.T) {
			sp := place.plant(p, []byte(needle))
			s.knownContent(t, sp)
			found := scan(sp, s.cans)

			joined := strings.Join(found, "\n")
			if len(found) == 0 || !strings.Contains(joined, place.want) {
				t.Errorf(
					"the scan over a %s planted with a canary answered %q, want it named by %q",
					place.name,
					joined,
					place.want,
				)
			}
		})
	}

	// Each spelling of one canary is planted in the logger on its own, so a
	// scan that stopped reading a spelling fails here, and not only on the
	// day a real leak takes that spelling. The value is fixed and made for
	// this: 0xfb 0xff 0xbf encodes to "+/+/" in the standard alphabet and
	// "-_-_" in the URL one, eight bytes leave a padding, and a control byte,
	// a quote and bytes that are not UTF-8 keep the JSON and the Go-quoted
	// spellings apart. The spellings are written out here and not read from
	// the canary, which a scan that lost one would lose with it.
	fixed := []byte{0xfb, 0xff, 0xbf, 'a', '"', 0x01, 0xfb, 0xef}
	j, _ := json.Marshal(string(fixed))

	spellings := []string{
		string(fixed),
		base64.StdEncoding.EncodeToString(fixed),
		base64.RawStdEncoding.EncodeToString(fixed),
		base64.URLEncoding.EncodeToString(fixed),
		base64.RawURLEncoding.EncodeToString(fixed),
		hex.EncodeToString(fixed),
		strings.ToUpper(hex.EncodeToString(fixed)),
		strings.Trim(string(j), `"`),
		strings.Trim(strconv.Quote(string(fixed)), `"`),
		fmt.Sprintf("%v", fixed),
		url.QueryEscape(string(fixed)),
	}
	for a := range spellings {
		for b := range a {
			if spellings[a] == spellings[b] {
				t.Fatalf("the fixed value's spellings %d and %d are the same string", b, a)
			}
		}
	}

	fixedCans := append(slices.Clone(s.cans), canaryOf("the fixed value", fixed))

	for i, form := range spellings {
		t.Run(fmt.Sprintf("planted-form/%d", i), func(t *testing.T) {
			sp := p
			sp.logger = append(slices.Clone(p.logger), form...)

			want := fmt.Sprintf("the logger holds the fixed value, in the form %q", form)
			if found := scan(sp, fixedCans); !slices.Contains(found, want) {
				t.Errorf(
					"the fixed value's spelling %d planted in the logger: answered %q, want %q",
					i,
					found,
					want,
				)
			}
		})
	}

	// The session tokens' canaries read what they stand for: scanned over the
	// places with the minting answers left in, each is found, and a token
	// spliced into the logger is found after the carve-out.
	t.Run("planted/session-tokens", func(t *testing.T) {
		for _, m := range s.mints {
			for _, c := range m.cans {
				if len(scan(p, []leakCanary{c})) == 0 {
					t.Errorf("%s scanned over every answer: not found, "+
						"want it in the answer that mints it", c.name)
				}

				sp := p
				sp.logger = append(slices.Clone(p.logger), c.forms[0]...)

				want := fmt.Sprintf("the logger holds %s, in the form %q", c.name, c.forms[0])
				if found := scan(withoutBody(sp, m.index), m.cans); !slices.Contains(
					found,
					want,
				) {
					t.Errorf("%s planted in the logger: answered %q, want %q", c.name, found, want)
				}
			}
		}
	})
}
