//go:build integration

package content

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	kmipgo "github.com/gemalto/kmip-go"
	"github.com/gemalto/kmip-go/kmip14"
	"github.com/gemalto/kmip-go/ttlv"
	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/kmip"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// The salvage wrap under a key service, against the harness's PyKMIP server
// (service:kmip): the store's client key is sealed in the secret store as an
// operator's write leaves it, and only the content wiring unseals it.

// kmipTagLen is the GCM tag the key service's wraps carry.
const kmipTagLen = 16

// kmipHarness is the harness's server and the client material its
// environment names: the client key's bytes are read for sealing and never
// printed.
type kmipHarness struct {
	endpoint, certPath, caPath string
	clientKey                  []byte
	admin                      *kmip.Client
}

// harnessKMIP is the harness's server, or a skip naming DITTOFS_TEST_KMIP.
func harnessKMIP(t *testing.T) kmipHarness {
	t.Helper()
	if os.Getenv("DITTOFS_TEST_KMIP") != "1" {
		t.Skip("DITTOFS_TEST_KMIP=1 required: start service:kmip with `dt services up kmip`")
	}
	h := kmipHarness{
		endpoint: os.Getenv("DITTOFS_TEST_KMIP_ENDPOINT"),
		certPath: os.Getenv("DITTOFS_TEST_KMIP_CERT"),
		caPath:   os.Getenv("DITTOFS_TEST_KMIP_CA"),
	}
	keyPath := os.Getenv("DITTOFS_TEST_KMIP_KEY")
	if h.endpoint == "" || h.certPath == "" || h.caPath == "" || keyPath == "" {
		t.Fatal("DITTOFS_TEST_KMIP_{ENDPOINT,CERT,KEY,CA} all required; restart service:kmip with `dt services up kmip`")
	}
	var err error
	if h.clientKey, err = os.ReadFile(keyPath); err != nil {
		t.Fatalf("read DITTOFS_TEST_KMIP_KEY: %v", err)
	}
	cert, err := os.ReadFile(h.certPath)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(h.caPath)
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg, err := kmip.TLSConfig(cert, h.clientKey, ca)
	if err != nil {
		t.Fatalf("the harness's TLS configuration: %v", err)
	}
	h.admin = kmip.NewClient(h.endpoint, tlsCfg, 0)
	return h
}

type kmipUID struct{ UniqueIdentifier string }

type kmipRevoke struct {
	UniqueIdentifier string
	RevocationReason struct{ RevocationReasonCode kmip14.RevocationReasonCode }
}

type kmipKeyName struct {
	NameValue string
	NameType  kmip14.NameType
}

type kmipGCM struct {
	BlockCipherMode        kmip14.BlockCipherMode
	CryptographicAlgorithm kmip14.CryptographicAlgorithm
	TagLength              int
}

type kmipDecrypt struct {
	UniqueIdentifier                      string
	CryptographicParameters               kmipGCM
	Data                                  []byte
	IVCounterNonce                        []byte
	AuthenticatedEncryptionAdditionalData []byte
	AuthenticatedEncryptionTag            []byte
}

// newKey creates an Active AES-256 key named name on the server, revoked and
// destroyed when the test ends.
func (h kmipHarness) newKey(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	raw, err := h.admin.Do(ctx, kmip14.OperationCreate, kmipgo.CreateRequestPayload{
		ObjectType: kmip14.ObjectTypeSymmetricKey,
		TemplateAttribute: kmipgo.TemplateAttribute{Attribute: []kmipgo.Attribute{
			{AttributeName: "Cryptographic Algorithm", AttributeValue: kmip14.CryptographicAlgorithmAES},
			{AttributeName: "Cryptographic Length", AttributeValue: 256},
			{AttributeName: "Cryptographic Usage Mask", AttributeValue: kmip14.CryptographicUsageMaskEncrypt | kmip14.CryptographicUsageMaskDecrypt},
			{AttributeName: "Name", AttributeValue: kmipKeyName{NameValue: name, NameType: kmip14.NameTypeUninterpretedTextString}},
		}},
	})
	if err != nil {
		t.Fatalf("Create a key named %q: %v", name, err)
	}
	var resp kmipgo.CreateResponsePayload
	if err := ttlv.Unmarshal(raw, &resp); err != nil || resp.UniqueIdentifier == "" {
		t.Fatalf("decode the Create response: %v, UID %q", err, resp.UniqueIdentifier)
	}
	uid := resp.UniqueIdentifier
	t.Cleanup(func() {
		r := kmipRevoke{UniqueIdentifier: uid}
		r.RevocationReason.RevocationReasonCode = kmip14.RevocationReasonCodeCessationOfOperation
		_, _ = h.admin.Do(context.Background(), kmip14.OperationRevoke, r)
		_, _ = h.admin.Do(context.Background(), kmip14.OperationDestroy, kmipgo.DestroyRequestPayload{UniqueIdentifier: uid})
	})
	if _, err := h.admin.Do(ctx, kmip14.OperationActivate, kmipUID{UniqueIdentifier: uid}); err != nil {
		t.Fatalf("Activate key %s: %v", uid, err)
	}
}

// unwrap opens a salvage key's stored wrap through the server, as an
// operator's tool would: the stored-wrap layout (RFC 5 Appendix B.1), its
// key-service wrap of IV, tag and data, and the salvage key's associated data
// over export.
func (h kmipHarness) unwrap(t *testing.T, stored, export []byte) []byte {
	t.Helper()
	const (
		kindW, idLenW, lenW, versionW = 1, 2, 4, 1
		// kindKeyService is the stored wrap's kind for a key-service wrap.
		kindKeyService = 0x02
	)
	if len(stored) < kindW+idLenW || stored[0] != kindKeyService {
		t.Fatalf("the salvage key's stored wrap: %d bytes of kind %#x, want a key-service wrap, kind %#x", len(stored), stored[:min(len(stored), kindW)], kindKeyService)
	}
	idLen := int(binary.BigEndian.Uint16(stored[kindW:]))
	if len(stored) < kindW+idLenW+idLen {
		t.Fatalf("the salvage key's stored wrap: %d bytes, too short for its %d-byte master-key ID", len(stored), idLen)
	}
	id := stored[kindW+idLenW : kindW+idLenW+idLen]
	if len(stored) < kindW+idLenW+idLen+lenW+versionW+idLenW {
		t.Fatalf("the salvage key's stored wrap: %d bytes, too short for the wrap's header", len(stored))
	}
	wrap := stored[kindW+idLenW+idLen+lenW:]
	ivLen := int(binary.BigEndian.Uint16(wrap[versionW:]))
	if len(wrap) < versionW+idLenW+ivLen+kmipTagLen {
		t.Fatalf("the key service's wrap: %d bytes, too short for a %d-byte IV and its tag", len(wrap), ivLen)
	}
	iv := wrap[versionW+idLenW : versionW+idLenW+ivLen]
	tag := wrap[versionW+idLenW+ivLen : versionW+idLenW+ivLen+kmipTagLen]
	data := wrap[versionW+idLenW+ivLen+kmipTagLen:]
	uid := string(id[bytes.LastIndexByte(id, '/')+1:])

	lp := func(b, v []byte) []byte { return append(binary.BigEndian.AppendUint32(b, uint32(len(v))), v...) }
	aad := lp(lp(lp(nil, nil), []byte("salvage-key")), export)
	raw, err := h.admin.Do(context.Background(), kmip14.OperationDecrypt, kmipDecrypt{
		UniqueIdentifier:                      uid,
		CryptographicParameters:               kmipGCM{BlockCipherMode: kmip14.BlockCipherModeGCM, CryptographicAlgorithm: kmip14.CryptographicAlgorithmAES, TagLength: kmipTagLen},
		Data:                                  data,
		IVCounterNonce:                        iv,
		AuthenticatedEncryptionAdditionalData: aad,
		AuthenticatedEncryptionTag:            tag,
	})
	if err != nil {
		t.Fatalf("Decrypt the salvage key's wrap under UID %s: %v", uid, err)
	}
	var resp struct{ Data []byte }
	if err := ttlv.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode the Decrypt response: %v", err)
	}
	return resp.Data
}

// A share's store whose master key is in the key service wraps the salvage
// key through it, though a later store holds a key file: its client key is
// unsealed from the secret store, and the server unwraps the wrap to the key
// the Seal used. A client key sealed for another store's owner then fails
// the export, never falling through to the key file. A wrapper that leaves
// the client key unsealed, or passes over the key service, fails here.
func TestSalvageWrapsUnderAKeyServiceMasterKey(t *testing.T) {
	h := harnessKMIP(t)
	name := strings.ReplaceAll(t.Name(), "/", "-") + "-" + uuid.NewString()
	h.newKey(t, name)

	k, _, _ := keysOver(t)
	cp := k.Settings.(metadata.ControlPlane)
	service, file := [16]byte{0x01}, [16]byte{0x02}
	gens := map[string]uint64{}
	put := func(key string, value []byte) {
		t.Helper()
		row := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: service}, Key: key, Value: value}
		gen, err := cp.PutSetting(t.Context(), row, gens[key])
		if err != nil {
			t.Fatal(err)
		}
		gens[key] = gen
	}
	materials, err := json.Marshal(map[string]any{"kmip": map[string]string{
		"endpoint": h.endpoint, "key": name, "client_cert": h.certPath, "server_ca": h.caPath,
	}})
	if err != nil {
		t.Fatal(err)
	}
	put(keyMaterials, materials)
	p := secretsOver(t, cp)
	k.Secrets = p
	sealFor := func(store [16]byte) {
		t.Helper()
		owner := entity.SecretOwner{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: store}, Key: keyKMIPClientKey}
		ref, err := json.Marshal(sealSecret(t, cp, p, owner, h.clientKey))
		if err != nil {
			t.Fatal(err)
		}
		put(keyKMIPClientKey, ref)
	}
	sealFor(service)
	namespaceOn(t, k, service, true)
	keyedStore(t, k, file)
	namespaceOn(t, k, file, true)

	export := []byte("the export the salvage key is bound to")
	w, release, err := k.salvageWrapper(t.Context(), journal.JournalID{1}, 7)
	if err != nil {
		t.Fatalf("the wrapper of a key-service store: %v", err)
	}
	key, wrap, err := w.WrapSalvageKey(t.Context(), export)
	release()
	if err != nil {
		t.Fatalf("wrap a salvage key under the key service: %v", err)
	}
	if got := h.unwrap(t, wrap, export); !bytes.Equal(got, key) {
		t.Error("the server unwraps the salvage key's wrap to other bytes than the key the Seal took")
	}

	// The row now names a client key sealed for the key-file store.
	sealFor(file)
	if _, _, err := k.salvageWrapper(t.Context(), journal.JournalID{1}, 7); !errors.Is(err, keys.ErrMaterialUnavailable) || !strings.Contains(err.Error(), keyKMIPClientKey) {
		t.Errorf("a client key sealed for another store: %v, want the export refused naming %s", err, keyKMIPClientKey)
	}
}
