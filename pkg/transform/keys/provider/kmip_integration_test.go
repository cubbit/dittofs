//go:build integration

package provider

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	kmipgo "github.com/gemalto/kmip-go"
	"github.com/gemalto/kmip-go/kmip14"
	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/kmip"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/transform"
	tkeys "github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/transformtest"
)

// The rows of the key-service custody against the harness's PyKMIP server
// (service:kmip). Each test creates the keys it uses under a Name of its own,
// since the server's database outlives a run, and revokes and destroys them
// when it ends. Nothing stands in for the server: the key records are metadata
// over Badger in memory, the audit is the server's own log, and the server
// certificate's expiry is the client's injected clock.

// live is the harness's KMIP server and the client material its environment
// names.
type live struct {
	endpoint  string
	certPath  string
	clientKey []byte
	caPath    string
	caKeyPath string
	logPath   string
	// deactivatedUID is the UID of the harness's revoked dittofs-deactivated.
	deactivatedUID string
	admin          *kmip.Client // the test's own client, for the keys it creates
}

// liveKMIP is the harness's server, or a skip naming DITTOFS_TEST_KMIP when it
// is unset; once set, every variable the rows read must be.
func liveKMIP(t *testing.T) live {
	t.Helper()
	if os.Getenv("DITTOFS_TEST_KMIP") != "1" {
		t.Skip("DITTOFS_TEST_KMIP=1 required: start service:kmip with `dt services up kmip`")
	}
	l := live{
		endpoint:  os.Getenv("DITTOFS_TEST_KMIP_ENDPOINT"),
		certPath:  os.Getenv("DITTOFS_TEST_KMIP_CERT"),
		caPath:    os.Getenv("DITTOFS_TEST_KMIP_CA"),
		caKeyPath: os.Getenv("DITTOFS_TEST_KMIP_CA_KEY"),
		logPath:   os.Getenv("DITTOFS_TEST_KMIP_LOG"),
	}
	keyPath := os.Getenv("DITTOFS_TEST_KMIP_KEY")
	l.deactivatedUID = os.Getenv("DITTOFS_TEST_KMIP_DEACTIVATED_KEY_UID")
	if l.endpoint == "" || l.certPath == "" || keyPath == "" || l.caPath == "" || l.caKeyPath == "" || l.logPath == "" || l.deactivatedUID == "" {
		t.Fatal("DITTOFS_TEST_KMIP_{ENDPOINT,CERT,KEY,CA,CA_KEY,LOG,DEACTIVATED_KEY_UID} all required; restart service:kmip with `dt services up kmip`")
	}
	var err error
	if l.clientKey, err = os.ReadFile(keyPath); err != nil {
		t.Fatalf("read DITTOFS_TEST_KMIP_KEY: %v", err)
	}
	cert := readFile(t, l.certPath)
	tlsCfg, err := kmip.TLSConfig(cert, l.clientKey, readFile(t, l.caPath))
	if err != nil {
		t.Fatalf("the harness's TLS configuration: %v", err)
	}
	l.admin = kmip.NewClient(l.endpoint, tlsCfg, 0)
	return l
}

// config is the custody configuration of the master key named name, over
// the harness's client certificate.
func (l live) config(name string) KMIPConfig {
	return KMIPConfig{Endpoint: l.endpoint, Key: name, ClientCert: l.certPath, ClientKey: l.clientKey, ServerCA: l.caPath}
}

// keyName is a Name no earlier run used: the test's name and a random suffix.
func keyName(t *testing.T) string {
	return strings.NewReplacer("/", "-", " ", "-").Replace(t.Name()) + "-" + uuid.NewString()
}

// The payloads of the operations only these tests send.

type uidPayload struct {
	UniqueIdentifier string
}

type revocationReason struct {
	RevocationReasonCode kmip14.RevocationReasonCode
}

type revokeRequest struct {
	UniqueIdentifier string
	RevocationReason revocationReason
}

type deleteAttributeRequest struct {
	UniqueIdentifier string
	AttributeName    string
	AttributeIndex   int
}

// newKey creates an Active AES-256 key under name, with the usage PyKMIP's
// Encrypt and Decrypt require, and revokes and destroys it when the test
// ends, since PyKMIP refuses to destroy an Active key.
func (l live) newKey(t *testing.T, name string) string {
	t.Helper()
	ctx := context.Background()
	raw, err := l.admin.Do(ctx, kmip14.OperationCreate, kmipgo.CreateRequestPayload{
		ObjectType: kmip14.ObjectTypeSymmetricKey,
		TemplateAttribute: kmipgo.TemplateAttribute{Attribute: []kmipgo.Attribute{
			{AttributeName: "Cryptographic Algorithm", AttributeValue: kmip14.CryptographicAlgorithmAES},
			{AttributeName: "Cryptographic Length", AttributeValue: 256},
			{AttributeName: "Cryptographic Usage Mask", AttributeValue: kmip14.CryptographicUsageMaskEncrypt | kmip14.CryptographicUsageMaskDecrypt},
			{AttributeName: "Name", AttributeValue: kmipName{NameValue: name, NameType: kmip14.NameTypeUninterpretedTextString}},
		}},
	})
	if err != nil {
		t.Fatalf("Create a key named %q: %v", name, err)
	}
	var resp kmipgo.CreateResponsePayload
	if err := decodeTTLV(raw, &resp); err != nil || resp.UniqueIdentifier == "" {
		t.Fatalf("decode the Create response: %v, UID %q", err, resp.UniqueIdentifier)
	}
	uid := resp.UniqueIdentifier
	t.Cleanup(func() {
		_ = l.revoke(uid)
		if _, err := l.admin.Do(context.Background(), kmip14.OperationDestroy, kmipgo.DestroyRequestPayload{UniqueIdentifier: uid}); err != nil && !itemNotFound(err) {
			t.Errorf("Destroy key %s: %v", uid, err)
		}
	})
	if _, err := l.admin.Do(ctx, kmip14.OperationActivate, uidPayload{UniqueIdentifier: uid}); err != nil {
		t.Fatalf("Activate key %s: %v", uid, err)
	}
	return uid
}

// revoke moves the key uid to Deactivated.
func (l live) revoke(uid string) error {
	return l.revokeFor(uid, kmip14.RevocationReasonCodeCessationOfOperation)
}

// revokeFor revokes the key uid for reason: PyKMIP leaves it Compromised for
// a key compromise and Deactivated for any other reason.
func (l live) revokeFor(uid string, reason kmip14.RevocationReasonCode) error {
	_, err := l.admin.Do(context.Background(), kmip14.OperationRevoke, revokeRequest{
		UniqueIdentifier: uid,
		RevocationReason: revocationReason{RevocationReasonCode: reason},
	})
	return err
}

// signed is a client certificate the harness CA signs, valid from notBefore to
// notAfter, under the client identity the server owns the tests' keys by: its
// path and its key's PEM.
func (l live) signed(t *testing.T, notBefore, notAfter time.Time) (string, []byte) {
	t.Helper()
	ca, caKey := l.ca(t)
	if notAfter.After(ca.NotAfter) {
		notAfter = ca.NotAfter
	}
	return issue(t, ca, caKey, notBefore, notAfter)
}

// ca is the harness CA's certificate and key.
func (l live) ca(t *testing.T) (*x509.Certificate, any) {
	t.Helper()
	block, _ := pem.Decode(readFile(t, l.caPath))
	if block == nil {
		t.Fatal("DITTOFS_TEST_KMIP_CA holds no PEM block")
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse the harness CA: %v", err)
	}
	block, _ = pem.Decode(readFile(t, l.caKeyPath))
	if block == nil {
		t.Fatal("DITTOFS_TEST_KMIP_CA_KEY holds no PEM block")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if key, err = x509.ParseECPrivateKey(block.Bytes); err != nil {
			t.Fatalf("parse the harness CA key: %v", err)
		}
	}
	return ca, key
}

// issue writes a client certificate signed by parent's key, valid from
// notBefore to notAfter, returning its path and its key's PEM. A nil parent
// makes it self-signed: a CA the server never heard of.
func issue(t *testing.T, parent *x509.Certificate, parentKey any, notBefore, notAfter time.Time) (string, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate a client key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatalf("draw a serial: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "dittofs-kmip-client"},
		DNSNames:     []string{"dittofs-kmip-client"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if parent == nil {
		tmpl.IsCA, tmpl.BasicConstraintsValid = true, true
		tmpl.KeyUsage |= x509.KeyUsageCertSign
		tmpl.ExtKeyUsage = append(tmpl.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatalf("sign a client certificate: %v", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("encode the client key: %v", err)
	}
	path := filepath.Join(t.TempDir(), "cert.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write the certificate: %v", err)
	}
	return path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
}

// window is a span of the server's log, from a mark to a read.
type window struct {
	path   string
	start  os.FileInfo
	offset int64
}

// mark starts a window of the server's log at its end. The log names each
// operation but not its key, so a window holds only this test's calls when
// no other client reaches the server meanwhile: integration runs its packages
// one at a time (-p 1), and a test of this package runs alone.
func (l live) mark(t *testing.T) window {
	t.Helper()
	fi, err := os.Stat(l.logPath)
	if err != nil {
		t.Fatalf("stat the server's log: %v", err)
	}
	return window{path: l.logPath, start: fi, offset: fi.Size()}
}

// read returns what the log gained since the mark. A log the server's handler
// rotated once is read on through the rotated file; one rotated more often,
// or truncated, fails the test rather than pass on a window missing lines.
func (w window) read(t *testing.T) string {
	t.Helper()
	fi, err := os.Stat(w.path)
	if err != nil {
		t.Fatalf("stat the server's log: %v", err)
	}
	if os.SameFile(fi, w.start) {
		if fi.Size() < w.offset {
			t.Fatalf("the server's log shrank from %d to %d bytes during the window", w.offset, fi.Size())
		}
		return w.from(t, w.path, w.offset)
	}
	rotated := w.path + ".1"
	if old, err := os.Stat(rotated); err != nil || !os.SameFile(old, w.start) {
		t.Fatalf("the server's log rotated more than once during the window, or %s is not the file the window began in", rotated)
	}
	return w.from(t, rotated, w.offset) + w.from(t, w.path, 0)
}

func (w window) from(t *testing.T, path string, offset int64) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open the server's log: %v", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.NewSectionReader(f, offset, 1<<40))
	if err != nil {
		t.Fatalf("read the server's log: %v", err)
	}
	return string(b)
}

// ops counts the operations of kind op the server logged in text.
func ops(text, op string) int {
	return strings.Count(text, "Processing operation: "+op+"\n")
}

// store is metadata's key records over Badger in memory, and the store under
// them.
func store(t *testing.T) (KeyRecords, kv.KV) {
	t.Helper()
	db := openBadger(t, "")
	if err := metadata.Init(context.Background(), db, uuid.New()); err != nil {
		t.Fatalf("metadata.Init: %v", err)
	}
	return storeOver(t, db), db
}

// wrapCounts is the number of master keys' wrap counts db holds.
func wrapCounts(t *testing.T, db kv.KV) int {
	t.Helper()
	n := 0
	err := db.View(context.Background(), func(r kv.Reader) error {
		for _, err := range r.Scan([]byte{keys.KindMKW}, nil) {
			if err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan the wrap counts: %v", err)
	}
	return n
}

// newKMIP is a provider of cfg's key service over records.
func newKMIP(t *testing.T, cfg KMIPConfig, records KeyRecords, storage ...StorageKey) *Provider {
	t.Helper()
	p, err := New(context.Background(), Config{KMIP: cfg}, Deps{Store: testStore, KeysObjects: newBuckets().objects, Records: records, Rand: rand.Reader, StorageKeys: storage})
	if err != nil {
		t.Fatalf("New over the key service: %v", err)
	}
	return p
}

// roundTrip seals a body through c under ns's current data key and decodes it.
func roundTrip(ctx context.Context, c transform.Chain, ns entity.NamespaceID) error {
	a, err := c.Pin(ctx, ns)
	if err != nil {
		return err
	}
	defer a.Release()
	hash, plain := [32]byte{7}, []byte("a body sealed under a key the key service unwrapped")
	body, census, err := a.Encode(ctx, nil, hash, plain)
	if err != nil {
		return err
	}
	if bytes.Contains(body, plain) {
		return errors.New("the encoded body holds the plaintext")
	}
	out, err := c.Decode(ctx, ns, nil, hash, body, len(plain), census)
	if err != nil {
		return err
	}
	if !bytes.Equal(out, plain) {
		return errors.New("the body decoded to other bytes")
	}
	return nil
}

// The custody conformance suite over the key service: its AAD rows among
// them, each against the real server.
func TestKMIPCustody(t *testing.T) {
	l := liveKMIP(t)
	runCustody(t, func(t *testing.T) custody {
		name := keyName(t)
		l.newKey(t, name)
		ks, err := newKeyService(l.config(name), nil, nil)
		if err != nil {
			t.Fatalf("newKeyService: %v", err)
		}
		return ks
	})
}

// A provider over the custody creates three encrypting namespaces with no
// escrow check, counts no wrap against the key file's bound, and a fresh one
// opens them through Decrypts alone: the server's log gains no Get, so the
// master key never left it. A body sealed by aes-gcm round-trips under one
// namespace's data key, and a record copied to another namespace does not
// unwrap there.
func TestKMIPOpenUnwrapsThroughTheServer(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	name := keyName(t)
	uid := l.newKey(t, name)
	records, db := store(t)

	creator := newKMIP(t, l.config(name), records)
	namespaces := []entity.NamespaceID{entity.NewNamespaceID(), entity.NewNamespaceID(), entity.NewNamespaceID()}
	wrapped := 0
	for _, ns := range namespaces {
		// The configuration records no escrow pass, so a refusal here is the
		// key file's escrow rule applied to a key service.
		if err := creator.CreateKeys(ctx, ns, true); err != nil {
			t.Fatalf("CreateKeys of an encrypting namespace with no escrow check = %v, want nil", err)
		}
		for _, row := range loadRows(t, records, ns) {
			rec, err := decodeKeyRecord(row.Record)
			if err != nil {
				t.Fatalf("decode the %s record: %v", row.Kind, err)
			}
			if len(rec.masterKeyID) != 0 {
				wrapped++
			}
		}
	}
	if wrapped < 3*len(namespaces) {
		t.Fatalf("%d wrapped records over %d namespaces, want at least 3 each", wrapped, len(namespaces))
	}

	if n := wrapCounts(t, db); n != 0 {
		t.Errorf("wrap counts after creating %d namespaces under a key service = %d, want none", len(namespaces), n)
	}
	// The same scan over a key file's store finds its count, so it reads
	// where the counts are.
	fileRecords, fileDB := store(t)
	if err := newOver(t, escrowedConfig(t), fileRecords).CreateKeys(ctx, entity.NewNamespaceID(), true); err != nil {
		t.Fatalf("control: CreateKeys under a key file: %v", err)
	}
	if n := wrapCounts(t, fileDB); n != 1 {
		t.Fatalf("control: wrap counts after a key file's creation = %d, want 1", n)
	}

	// The counts below are of lines the server writes as it processes an
	// operation; a Get and an Encrypt each show as one, so a count of none
	// names an operation that did not run, not a wording that never matches.
	control := l.mark(t)
	if _, err := l.admin.GetSymmetricKey(ctx, uid); err != nil {
		t.Fatalf("control: Get the test key: %v", err)
	}
	if err := creator.CreateKeys(ctx, entity.NewNamespaceID(), false); err != nil {
		t.Fatalf("control: CreateKeys: %v", err)
	}
	if text := control.read(t); ops(text, "Get") != 1 || ops(text, "Encrypt") < 1 {
		t.Fatalf("control: the server logged %d Gets and %d Encrypts for one Get and one creation, want 1 and at least 1", ops(text, "Get"), ops(text, "Encrypt"))
	}

	opener := newKMIP(t, l.config(name), records)
	w := l.mark(t)
	for _, ns := range namespaces {
		if err := opener.Open(ctx, ns); err != nil {
			t.Fatalf("Open namespace %s: %v", ns, err)
		}
	}
	audit := w.read(t)
	if n := ops(audit, "Get"); n != 0 {
		t.Errorf("the server logged %d Gets while the namespaces opened, want none", n)
	}
	if n := ops(audit, "Decrypt"); n < wrapped {
		t.Errorf("the server logged %d Decrypts while the namespaces opened, want at least %d, one per wrapped record", n, wrapped)
	}

	if err := roundTrip(ctx, encrypting(t, opener), namespaces[0]); err != nil {
		t.Errorf("a body through aes-gcm under namespace %s's data key: %v", namespaces[0], err)
	}

	moved := entity.NewNamespaceID()
	var dataKey Row
	for _, row := range loadRows(t, records, namespaces[0]) {
		if row.Kind == tkeys.KindDataKey {
			dataKey = row
		}
	}
	if err := records.Update(ctx, moved, func(seq uint64, _ []Row) (uint64, []Row, error) { return seq, []Row{dataKey}, nil }); err != nil {
		t.Fatalf("copy the data-key record to namespace %s: %v", moved, err)
	}
	if err := newKMIP(t, l.config(name), records).Open(ctx, moved); !isOnly(err, tkeys.ErrMaterialUnavailable) {
		t.Errorf("Open of a namespace holding another namespace's data-key record = %v, want ErrMaterialUnavailable", err)
	}
}

// The server bound exactly the key wrap AAD: the IV, tag and data of one
// stored wrap, opened here with AES-256-GCM under the test key's own bytes,
// give the record's key under the AAD vector and fail under any other.
func TestKMIPWrapBindsTheKeyWrapAAD(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	name := keyName(t)
	uid := l.newKey(t, name)
	v := transformtest.LoadVectors(t).KeyWrap

	ks, err := newKeyService(l.config(name), nil, nil)
	if err != nil {
		t.Fatalf("newKeyService: %v", err)
	}
	stored, err := ks.wrap(ctx, sealIn{aad: wrapAAD(v.Namespace[:], v.Kind, v.KeyID), key: v.Key})
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	s, err := parseStoredWrap(stored[0])
	if err != nil {
		t.Fatalf("parse the stored wrap: %v", err)
	}
	if want := l.endpoint + "/" + uid; string(s.masterKeyID) != want {
		t.Errorf("stored wrap's master-key ID = %q, want %q", s.masterKeyID, want)
	}
	iv, tag, data, err := parseKMIPWrap(s.wrap)
	if err != nil {
		t.Fatalf("parse the wrap bytes: %v", err)
	}

	master, err := l.admin.GetSymmetricKey(ctx, uid)
	if err != nil {
		t.Fatalf("Get the test key's bytes: %v", err)
	}
	block, err := aes.NewCipher(master)
	if err != nil {
		t.Fatalf("AES over the test key: %v", err)
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, len(iv))
	if err != nil {
		t.Fatalf("GCM with a %d-byte IV: %v", len(iv), err)
	}
	sealed := append(bytes.Clone(data), tag...)
	got, err := gcm.Open(nil, iv, sealed, v.AAD)
	if err != nil || !bytes.Equal(got, v.Key) {
		t.Fatalf("open under the key wrap AAD vector = %x, %v; want the vector's key %x", got, err, v.Key)
	}
	flipped := bytes.Clone(v.AAD)
	flipped[len(flipped)-1] ^= 0x01
	for _, tc := range []struct {
		name string
		aad  []byte
	}{
		{"no AAD", nil},
		{"the AAD hex-encoded", []byte(hex.EncodeToString(v.AAD))},
		{"the AAD with its last byte changed", flipped},
		{"the key ID alone", []byte(v.KeyID)},
	} {
		if got, err := gcm.Open(nil, iv, sealed, tc.aad); err == nil {
			t.Errorf("open under %s = %x, want an error", tc.name, got)
		}
	}
}

// Each way the custody cannot reach the master key fails a namespace's Open
// with ErrMaterialUnavailable, never destroyed, and the chain over it pins
// nothing, so no body is written without encryption; a way that leaves the
// record's master key unreadable at the server the custody reaches refuses
// New itself, never as destroyed. Each refusal stands beside a control that
// opens. A Name nobody created and the revoked
// dittofs-deactivated cannot stop an Open, which unwraps by the UID a stored
// wrap names, so those rows refuse CreateKeys instead, beside a control that
// creates. No error any row returns carries the planted key's bytes in any
// encoding.
func TestKMIPOpenFailures(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	name := keyName(t)
	l.newKey(t, name)
	records, _ := store(t)

	planted := make([]byte, 32)
	if _, err := rand.Read(planted); err != nil {
		t.Fatalf("draw the planted key: %v", err)
	}
	plantAs := func(t *testing.T, p *Provider, ns entity.NamespaceID, fp [32]byte) {
		t.Helper()
		id := uuid.NewString()
		wraps, err := p.wrap(ctx, sealIn{aad: wrapAAD(ns[:], tkeys.KindDataKey, id), key: planted})
		if err != nil {
			t.Fatalf("wrap the planted key: %v", err)
		}
		s, err := parseStoredWrap(wraps[0])
		if err != nil {
			t.Fatalf("parse the planted key's stored wrap: %v", err)
		}
		rec := p.record(fp, bytes.Clone(s.masterKeyID), wraps[0])
		if err := records.Update(ctx, ns, func(seq uint64, _ []Row) (uint64, []Row, error) {
			return seq, []Row{{Kind: tkeys.KindDataKey, ID: id, State: stateCurrent, Record: rec}}, nil
		}); err != nil {
			t.Fatalf("write the planted record: %v", err)
		}
	}
	plant := func(t *testing.T, p *Provider, ns entity.NamespaceID) {
		t.Helper()
		plantAs(t, p, ns, fingerprint(planted))
	}
	ns := entity.NewNamespaceID()
	plant(t, newKMIP(t, l.config(name), records), ns)

	var seen []error
	// refused holds a provider that cannot reach the master key to the row:
	// its Open and the chain's Pin are unavailable, never destroyed.
	refused := func(t *testing.T, p *Provider, ns entity.NamespaceID) {
		t.Helper()
		err := p.Open(ctx, ns)
		seen = append(seen, err)
		if !isOnly(err, tkeys.ErrMaterialUnavailable) {
			t.Errorf("Open = %v, want ErrMaterialUnavailable and not ErrMaterialDestroyed", err)
		}
		err = roundTrip(ctx, encrypting(t, p), ns)
		seen = append(seen, err)
		if !isOnly(err, tkeys.ErrMaterialUnavailable) {
			t.Errorf("a body through aes-gcm = %v, want ErrMaterialUnavailable from Pin", err)
		}
	}
	// notBuilt holds a provider that reaches the server and cannot read the
	// state of the master key a record names to the row: New refuses it, as
	// a provider unreachable at start, and never as destroyed.
	notBuilt := func(t *testing.T, cfg KMIPConfig, now func() time.Time) {
		t.Helper()
		_, err := New(ctx, Config{KMIP: cfg}, Deps{Store: testStore, KeysObjects: newBuckets().objects, Records: records, Rand: rand.Reader, Now: now})
		seen = append(seen, err)
		if err == nil || errors.Is(err, tkeys.ErrMaterialDestroyed) || !strings.Contains(err.Error(), "read the state of master key") {
			t.Errorf("New with the master key's state unreadable = %v, want the state read's error, not ErrMaterialDestroyed", err)
		}
	}
	opens := func(t *testing.T, p *Provider, ns entity.NamespaceID) {
		t.Helper()
		if err := p.Open(ctx, ns); err != nil {
			t.Fatalf("control: Open = %v, want nil", err)
		}
		if err := roundTrip(ctx, encrypting(t, p), ns); err != nil {
			t.Fatalf("control: a body through aes-gcm: %v", err)
		}
	}

	t.Run("the control opens", func(t *testing.T) {
		opens(t, newKMIP(t, l.config(name), records), ns)
	})

	// A missing Name refuses the creation, which reads the primary version;
	// an Open, which reads no Name, is not refused by it.
	t.Run("a Name nobody created", func(t *testing.T) {
		if err := newKMIP(t, l.config(name), records).CreateKeys(ctx, entity.NewNamespaceID(), true); err != nil {
			t.Fatalf("control: CreateKeys under the test key's Name = %v, want nil", err)
		}
		missing := entity.NewNamespaceID()
		err := newKMIP(t, l.config(keyName(t)), records).CreateKeys(ctx, missing, true)
		seen = append(seen, err)
		if !isOnly(err, tkeys.ErrMaterialUnavailable) {
			t.Errorf("CreateKeys under a Name nobody created = %v, want ErrMaterialUnavailable", err)
		}
		if rows := loadRows(t, records, missing); len(rows) != 0 {
			t.Errorf("rows after the refused creation = %d, want none", len(rows))
		}
	})

	// Another endpoint qualifies the master key ID otherwise, so New reads
	// no state of the record's key and builds; its Pin is refused for that.
	t.Run("an endpoint nobody listens on", func(t *testing.T) {
		cfg := l.config(name)
		cfg.Endpoint = closedEndpoint(t)
		refused(t, newKMIP(t, cfg, records), ns)
	})

	t.Run("a server CA the server's certificate does not chain to", func(t *testing.T) {
		caPath, _ := issue(t, nil, nil, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		cfg := l.config(name)
		cfg.ServerCA = caPath
		notBuilt(t, cfg, nil)
	})

	t.Run("an expired client certificate", func(t *testing.T) {
		now := time.Now()
		cert, key := l.signed(t, now.Add(-time.Hour), now.Add(time.Hour))
		cfg := l.config(name)
		cfg.ClientCert, cfg.ClientKey = cert, key
		opens(t, newKMIP(t, cfg, records), ns)

		cert, key = l.signed(t, now.Add(-48*time.Hour), now.Add(-time.Hour))
		cfg.ClientCert, cfg.ClientKey = cert, key
		notBuilt(t, cfg, nil)
	})

	t.Run("the server's certificate expired on the client's clock", func(t *testing.T) {
		// The custody's TLS checks read Deps.Now.
		at := func(now time.Time) *Provider {
			p, err := New(ctx, Config{KMIP: l.config(name)}, Deps{Store: testStore, KeysObjects: newBuckets().objects, Records: records, Rand: rand.Reader, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatalf("New over the key service: %v", err)
			}
			return p
		}
		opens(t, at(time.Now()), ns)
		notBuilt(t, l.config(name), func() time.Time { return time.Now().AddDate(1, 0, 0) })
	})

	t.Run("a revoked key", func(t *testing.T) {
		revokedName := keyName(t)
		uid := l.newKey(t, revokedName)
		revokedNS := entity.NewNamespaceID()
		plant(t, newKMIP(t, l.config(revokedName), records), revokedNS)
		opens(t, newKMIP(t, l.config(revokedName), records), revokedNS)

		if err := l.revoke(uid); err != nil {
			t.Fatalf("Revoke key %s: %v", uid, err)
		}
		refused(t, newKMIP(t, l.config(revokedName), records), revokedNS)

		// The harness's revoked key exists, Deactivated, and is found by no
		// Locate of Active keys, so a namespace is never created under it and
		// nothing is sent to Encrypt under it.
		deactivated := l.deactivatedUID
		if st, err := l.admin.State(ctx, deactivated); err != nil || st != kmip14.StateDeactivated {
			t.Fatalf("control: the harness's dittofs-deactivated (UID %q) is %v, %v; want Deactivated", deactivated, st, err)
		}
		w := l.mark(t)
		err := newKMIP(t, l.config("dittofs-deactivated"), records).CreateKeys(ctx, entity.NewNamespaceID(), true)
		seen = append(seen, err)
		if !isOnly(err, tkeys.ErrMaterialUnavailable) {
			t.Errorf("CreateKeys under the revoked dittofs-deactivated = %v, want ErrMaterialUnavailable", err)
		}
		if n := ops(w.read(t), "Encrypt"); n != 0 {
			t.Errorf("the server logged %d Encrypts under the revoked dittofs-deactivated, want none", n)
		}
	})

	// The one row whose key reaches the process: the search below can find
	// it only in an error made where the key is held.
	t.Run("a key unwrapped that does not match its fingerprint", func(t *testing.T) {
		mismatched := entity.NewNamespaceID()
		p := newKMIP(t, l.config(name), records)
		plantAs(t, p, mismatched, fingerprint([]byte("other bytes")))
		err := newKMIP(t, l.config(name), records).Open(ctx, mismatched)
		seen = append(seen, err)
		if !isOnly(err, tkeys.ErrMaterialUnavailable) || !strings.Contains(err.Error(), "no longer matches its recorded fingerprint") {
			t.Errorf("Open of a record whose key does not match its fingerprint = %v, want ErrMaterialUnavailable naming the fingerprint", err)
		}
	})

	for i, err := range seen {
		if err == nil {
			continue
		}
		for form, s := range encodings(t, planted) {
			if strings.Contains(err.Error(), s) {
				t.Errorf("error %d (%v) holds the planted key %s", i, err, form)
			}
		}
	}
	if len(seen) == 0 {
		t.Error("no row returned an error to search")
	}
}

// The state read over an Active key, a revoked one and a destroyed one, which
// PyKMIP deletes, so its read finds Item Not Found: active, unavailable and
// unavailable, never destroyed.
func TestKMIPState(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	name := keyName(t)
	active := l.newKey(t, name)
	revoked := l.newKey(t, keyName(t)+"-revoked")
	destroyed := l.newKey(t, keyName(t)+"-destroyed")
	if err := l.revoke(revoked); err != nil {
		t.Fatalf("Revoke key %s: %v", revoked, err)
	}
	if err := l.revoke(destroyed); err != nil {
		t.Fatalf("Revoke key %s: %v", destroyed, err)
	}
	if _, err := l.admin.Do(ctx, kmip14.OperationDestroy, kmipgo.DestroyRequestPayload{UniqueIdentifier: destroyed}); err != nil {
		t.Fatalf("Destroy key %s: %v", destroyed, err)
	}

	ks, err := newKeyService(l.config(name), nil, nil)
	if err != nil {
		t.Fatalf("newKeyService: %v", err)
	}
	id := func(uid string) []byte {
		b, err := masterKeyIDOf(l.endpoint, uid)
		if err != nil {
			t.Fatalf("masterKeyIDOf %s: %v", uid, err)
		}
		return b
	}
	if err := ks.state(ctx, id(active)); err != nil {
		t.Errorf("state of an Active key = %v, want nil", err)
	}
	for _, tc := range []struct{ what, uid string }{{"a revoked key", revoked}, {"a destroyed key", destroyed}} {
		if err := ks.state(ctx, id(tc.uid)); !isOnly(err, tkeys.ErrMaterialUnavailable) {
			t.Errorf("state of %s = %v, want ErrMaterialUnavailable and not ErrMaterialDestroyed", tc.what, err)
		}
	}
}

// A running provider takes a new client certificate and key and a new
// timeout, and opens a namespace over the new client; a reconfigure whose
// client does not load is refused, and the provider opens the next one over
// the old client.
func TestKMIPReconfigure(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	name := keyName(t)
	l.newKey(t, name)
	records, _ := store(t)
	creator := newKMIP(t, l.config(name), records)
	created := func(t *testing.T) entity.NamespaceID {
		t.Helper()
		ns := entity.NewNamespaceID()
		if err := creator.CreateKeys(ctx, ns, true); err != nil {
			t.Fatalf("CreateKeys: %v", err)
		}
		return ns
	}
	p := newKMIP(t, l.config(name), records)
	ks := p.custody.(*keyService)

	cert, key := l.signed(t, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	cfg := l.config(name)
	cfg.ClientCert, cfg.ClientKey, cfg.Timeout = cert, key, 7*time.Second
	before := ks.conn.Load()
	if err := p.Reconfigure(ctx, Config{KMIP: cfg}); err != nil {
		t.Fatalf("Reconfigure to a new client certificate and timeout: %v", err)
	}
	if ks.conn.Load() == before {
		t.Fatal("the custody's client after Reconfigure is the old one")
	}
	ns := created(t)
	if err := p.Open(ctx, ns); err != nil {
		t.Errorf("Open of namespace %s over the new client: %v", ns, err)
	}

	swapped := ks.conn.Load()
	bad := cfg
	bad.ClientCert = filepath.Join(t.TempDir(), "absent.pem")
	if err := p.Reconfigure(ctx, Config{KMIP: bad}); err == nil {
		t.Error("Reconfigure to a client certificate that does not load = nil, want an error")
	}
	if ks.conn.Load() != swapped {
		t.Error("a refused Reconfigure replaced the running client")
	}
	ns = created(t)
	if err := p.Open(ctx, ns); err != nil {
		t.Errorf("Open of namespace %s after the refused Reconfigure: %v", ns, err)
	}

	// A certificate that loads but that the server refuses: the probe
	// refuses it before the swap, so a reconfigure that reused the running
	// certificate, or swapped before probing, fails here.
	expired, expiredKey := l.signed(t, time.Now().Add(-48*time.Hour), time.Now().Add(-time.Hour))
	refusedCfg := cfg
	refusedCfg.ClientCert, refusedCfg.ClientKey = expired, expiredKey
	if err := p.Reconfigure(ctx, Config{KMIP: refusedCfg}); !isOnly(err, tkeys.ErrMaterialUnavailable) {
		t.Errorf("Reconfigure to a client certificate the server refuses = %v, want the probe's ErrMaterialUnavailable", err)
	}
	if ks.conn.Load() != swapped {
		t.Error("a Reconfigure the server refused replaced the running client")
	}
	if err := p.Open(ctx, created(t)); err != nil {
		t.Errorf("Open after the Reconfigure the server refused: %v", err)
	}
}

// With a server name set, a reconfigure from 127.0.0.1 to localhost at the
// same port keeps the primary version's ID and the records unwrapping; with
// none, the read reports the new endpoint's ID.
func TestKMIPServerNameHoldsTheID(t *testing.T) {
	l := liveKMIP(t)
	// The system resolver keeps the descriptors of its first lookup for the
	// process's life, so localhost is resolved before the watch's baseline.
	if _, err := net.DefaultResolver.LookupHost(context.Background(), "localhost"); err != nil {
		t.Fatalf("resolve localhost: %v", err)
	}
	prof.Watch(t, prof.Options{})
	ctx := context.Background()
	name := keyName(t)
	uid := l.newKey(t, name)
	_, port, err := net.SplitHostPort(l.endpoint)
	if err != nil {
		t.Fatalf("the harness endpoint %q: %v", l.endpoint, err)
	}
	ip, host := net.JoinHostPort("127.0.0.1", port), net.JoinHostPort("localhost", port)

	for _, tc := range []struct {
		serverName, before, after string
	}{
		{"kms-test", "kms-test/" + uid, "kms-test/" + uid},
		{"", ip + "/" + uid, host + "/" + uid},
	} {
		t.Run("server name "+tc.serverName, func(t *testing.T) {
			records, _ := store(t)
			cfg := l.config(name)
			cfg.Endpoint, cfg.ServerName = ip, tc.serverName
			p := newKMIP(t, cfg, records)
			ks := p.custody.(*keyService)
			ns := entity.NewNamespaceID()
			if err := p.CreateKeys(ctx, ns, true); err != nil {
				t.Fatalf("server name %q: CreateKeys: %v", tc.serverName, err)
			}
			if got, err := ks.primary(ctx); err != nil || string(got) != tc.before {
				t.Errorf("server name %q at %s: primary = %q, %v; want %q", tc.serverName, ip, got, err, tc.before)
			}
			cfg.Endpoint = host
			if err := p.Reconfigure(ctx, Config{KMIP: cfg}); err != nil {
				t.Fatalf("server name %q: Reconfigure to %s: %v", tc.serverName, host, err)
			}
			if got, err := ks.primary(ctx); err != nil || string(got) != tc.after {
				t.Errorf("server name %q after the move to %s: primary = %q, %v; want %q", tc.serverName, host, got, err, tc.after)
			}
			if err := newKMIP(t, cfg, records).Open(ctx, ns); err != nil {
				t.Errorf("server name %q: Open at %s of records made at %s: %v", tc.serverName, host, ip, err)
			}
		})
	}
}

// Two Active keys under one Name: the primary-version read fails twice,
// naming the key and the count, and a wrap attempted between the two sends
// no Encrypt.
func TestKMIPAmbiguousName(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	name := keyName(t)
	l.newKey(t, name)
	l.newKey(t, name)
	ks, err := newKeyService(l.config(name), nil, nil)
	if err != nil {
		t.Fatalf("newKeyService: %v", err)
	}
	read := func() {
		t.Helper()
		_, err := ks.primary(ctx)
		if !isOnly(err, tkeys.ErrMaterialUnavailable) || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "found 2 keys") {
			t.Errorf("primary of a Name two Active keys hold = %v, want ErrMaterialUnavailable naming %q and the count 2", err, name)
		}
	}

	read()
	w := l.mark(t)
	if got, err := ks.wrap(ctx, sealIn{aad: wrapAAD(make([]byte, 16), tkeys.KindDataKey, "k"), key: make([]byte, 32)}); err == nil {
		t.Errorf("wrap under an ambiguous Name = %x, want an error", got)
	}
	if n := ops(w.read(t), "Encrypt"); n != 0 {
		t.Errorf("the server logged %d Encrypts for a wrap under an ambiguous Name, want none", n)
	}
	read()
}

// A Name retargeted from one key to another, with no ReKey: the read reports
// the second key's ID, the next creation stores it, and the records under the
// first key still open under their own ID.
func TestKMIPRetargetedName(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	name := keyName(t)
	first := l.newKey(t, name)
	records, _ := store(t)
	p := newKMIP(t, l.config(name), records)
	ks := p.custody.(*keyService)
	before, after := entity.NewNamespaceID(), entity.NewNamespaceID()
	if err := p.CreateKeys(ctx, before, true); err != nil {
		t.Fatalf("CreateKeys before the retarget: %v", err)
	}

	second := l.newKey(t, name)
	if _, err := l.admin.Do(ctx, kmip14.OperationDeleteAttribute, deleteAttributeRequest{UniqueIdentifier: first, AttributeName: "Name"}); err != nil {
		t.Fatalf("DeleteAttribute Name of key %s: %v", first, err)
	}

	want := l.endpoint + "/" + second
	if got, err := ks.primary(ctx); err != nil || string(got) != want {
		t.Fatalf("primary after the retarget = %q, %v; want %q", got, err, want)
	}
	if err := p.CreateKeys(ctx, after, true); err != nil {
		t.Fatalf("CreateKeys after the retarget: %v", err)
	}
	for _, tc := range []struct {
		ns   entity.NamespaceID
		want string
	}{{before, l.endpoint + "/" + first}, {after, want}} {
		for _, row := range loadRows(t, records, tc.ns) {
			rec, err := decodeKeyRecord(row.Record)
			if err != nil {
				t.Fatalf("decode the %s record: %v", row.Kind, err)
			}
			if len(rec.masterKeyID) != 0 && string(rec.masterKeyID) != tc.want {
				t.Errorf("namespace %s's %s record names master key %q, want %q", tc.ns, row.Kind, rec.masterKeyID, tc.want)
			}
		}
		if err := newKMIP(t, l.config(name), records).Open(ctx, tc.ns); err != nil {
			t.Errorf("Open of namespace %s after the retarget: %v", tc.ns, err)
		}
	}
}

// A provider whose storage keys name the test key's UID creates no keys
// under it, and the server sees no Encrypt.
func TestKMIPStorageKeyRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})
	l := liveKMIP(t)
	ctx := context.Background()
	name := keyName(t)
	uid := l.newKey(t, name)
	records, _ := store(t)
	p := newKMIP(t, l.config(name), records, StorageKey{ID: uid})
	ns := entity.NewNamespaceID()

	w := l.mark(t)
	if err := p.CreateKeys(ctx, ns, true); !isOnly(err, tkeys.ErrMaterialUnavailable) || !strings.Contains(err.Error(), "storage wrapping key") {
		t.Errorf("CreateKeys under the storage key's UID = %v, want ErrMaterialUnavailable naming the storage wrapping key", err)
	}
	if n := ops(w.read(t), "Encrypt"); n != 0 {
		t.Errorf("the server logged %d Encrypts under the storage key, want none", n)
	}
	if rows := loadRows(t, records, ns); len(rows) != 0 {
		t.Errorf("rows after the refused creation = %d, want none", len(rows))
	}
}
