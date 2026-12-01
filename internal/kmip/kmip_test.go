package kmip

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gemalto/kmip-go"
	"github.com/gemalto/kmip-go/kmip14"
	"github.com/gemalto/kmip-go/ttlv"

	"github.com/cubbit/dittofs/internal/prof"
)

// selfSigned returns a self-signed ECDSA certificate and its key, as PEM.
func selfSigned(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kmip-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func TestTLSConfig(t *testing.T) {
	prof.Watch(t, prof.Options{})
	certPEM, keyPEM := selfSigned(t)
	_, otherKeyPEM := selfSigned(t)

	cfg, err := TLSConfig(certPEM, keyPEM, certPEM)
	if err != nil {
		t.Fatalf("TLSConfig with a CA: %v", err)
	}
	if len(cfg.Certificates) != 1 || cfg.RootCAs == nil {
		t.Fatalf("TLSConfig with a CA: %d certificates, RootCAs set %v; want 1 and the CA's pool", len(cfg.Certificates), cfg.RootCAs != nil)
	}
	if cfg.MinVersion != 0x0303 {
		t.Fatalf("MinVersion = %#x, want TLS 1.2", cfg.MinVersion)
	}

	for _, tc := range []struct {
		name          string
		cert, key, ca []byte
		want          string
	}{
		{"client cert not PEM", []byte("garbage"), keyPEM, certPEM, "load client cert"},
		{"key not PEM", certPEM, []byte("garbage"), certPEM, "load client cert"},
		{"key not the cert's", certPEM, otherKeyPEM, certPEM, "private key does not match public key"},
		{"empty CA", certPEM, keyPEM, []byte{}, "server CA has no PEM certs"},
		{"no CA", certPEM, keyPEM, nil, "server CA has no PEM certs"},
		{"CA not PEM", certPEM, keyPEM, []byte("not a pem certificate"), "server CA has no PEM certs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := TLSConfig(tc.cert, tc.key, tc.ca); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("TLSConfig: error %v, want one naming %q", err, tc.want)
			}
		})
	}
}

func TestExtractSymmetricKeyMaterial(t *testing.T) {
	prof.Watch(t, prof.Options{})
	material := []byte{1, 2, 3, 4}
	out, err := extractSymmetricKeyMaterial(&kmip.KeyValue{KeyMaterial: material})
	if err != nil || !bytes.Equal(out, material) {
		t.Fatalf("extract []byte: got %x, %v; want %x", out, err, material)
	}
	out[0] = 0xFF
	if material[0] == 0xFF {
		t.Fatal("extractSymmetricKeyMaterial aliased the input slice")
	}

	var buf bytes.Buffer
	enc := ttlv.NewEncoder(&buf)
	enc.EncodeByteString(kmip14.TagKeyMaterial, material)
	if err := enc.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	out, err = extractSymmetricKeyMaterial(&kmip.KeyValue{KeyMaterial: ttlv.TTLV(buf.Bytes())})
	if err != nil || !bytes.Equal(out, material) {
		t.Fatalf("extract TTLV byte string: got %x, %v; want %x", out, err, material)
	}

	buf.Reset()
	enc.EncodeTextString(kmip14.TagKeyMaterial, "text")
	if err := enc.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	for _, tc := range []struct {
		name string
		kv   *kmip.KeyValue
		want string
	}{
		{"nil KeyValue", nil, "missing KeyValue"},
		{"TTLV of another type", &kmip.KeyValue{KeyMaterial: ttlv.TTLV(buf.Bytes())}, "unexpected type"},
		{"unexpected go type", &kmip.KeyValue{KeyMaterial: 12345}, "unexpected go type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := extractSymmetricKeyMaterial(tc.kv); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("extract: error %v, want one naming %q", err, tc.want)
			}
		})
	}
}

// response marshals a one-item response message for op.
func response(t testing.TB, op kmip14.Operation, status kmip14.ResultStatus, reason kmip14.ResultReason, payload any) ttlv.TTLV {
	t.Helper()
	item := kmip.ResponseBatchItem{Operation: op, ResultStatus: status, ResponsePayload: payload}
	if status != kmip14.ResultStatusSuccess {
		item.ResultReason = reason
		item.ResultMessage = "no such object"
	}
	raw, err := ttlv.Marshal(kmip.ResponseMessage{
		ResponseHeader: kmip.ResponseHeader{
			ProtocolVersion: kmip.ProtocolVersion{ProtocolVersionMajor: 1, ProtocolVersionMinor: 4},
			TimeStamp:       time.Now(),
			BatchCount:      1,
		},
		BatchItem: []kmip.ResponseBatchItem{item},
	})
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	return raw
}

// getPayload is the decoded payload of a successful Get carrying material.
func getPayload(t testing.TB, objectType kmip14.ObjectType, material []byte) ttlv.TTLV {
	t.Helper()
	p := kmip.GetResponsePayload{ObjectType: objectType, UniqueIdentifier: "uid-1"}
	if material != nil {
		p.SymmetricKey = &kmip.SymmetricKey{KeyBlock: rawAES(material)}
	}
	return getPayloadOf(t, p)
}

// rawAES is the key block of material as a raw, unwrapped AES key.
func rawAES(material []byte) kmip.KeyBlock {
	return kmip.KeyBlock{
		KeyFormatType:          kmip14.KeyFormatTypeRaw,
		KeyValue:               &kmip.KeyValue{KeyMaterial: material},
		CryptographicAlgorithm: kmip14.CryptographicAlgorithmAES,
		CryptographicLength:    len(material) * 8,
	}
}

// getPayloadOf is p as the decoded payload of a successful Get.
func getPayloadOf(t testing.TB, p kmip.GetResponsePayload) ttlv.TTLV {
	t.Helper()
	raw, err := decodeResponse(kmip14.OperationGet, response(t, kmip14.OperationGet, kmip14.ResultStatusSuccess, 0, p))
	if err != nil {
		t.Fatalf("decodeResponse of a successful Get: %v", err)
	}
	return raw
}

// The response decode: each malformed or failed response is an error naming
// what was wrong, and none panics.
func TestDecodeResponse(t *testing.T) {
	prof.Watch(t, prof.Options{})
	noItems, err := ttlv.Marshal(kmip.ResponseMessage{ResponseHeader: kmip.ResponseHeader{
		ProtocolVersion: kmip.ProtocolVersion{ProtocolVersionMajor: 1, ProtocolVersionMinor: 4},
		TimeStamp:       time.Now(),
	}})
	if err != nil {
		t.Fatalf("marshal response with no items: %v", err)
	}
	for _, tc := range []struct {
		name string
		msg  ttlv.TTLV
		want []string
	}{
		{"no batch item", noItems, []string{"Get response has no batch items"}},
		{"failed status", response(t, kmip14.OperationGet, kmip14.ResultStatusOperationFailed, kmip14.ResultReasonItemNotFound, nil),
			[]string{"Get failed", "status=OperationFailed", "reason=ItemNotFound", "no such object"}},
		{"success with no payload", response(t, kmip14.OperationGet, kmip14.ResultStatusSuccess, 0, nil), []string{"Get payload is not TTLV", "<nil>"}},
		{"not TTLV", ttlv.TTLV{1, 2, 3}, []string{"unmarshal Get response"}},
		{"another operation", response(t, kmip14.OperationLocate, kmip14.ResultStatusSuccess, 0, kmip.GetResponsePayload{UniqueIdentifier: "uid-1"}),
			[]string{"Get response names operation Locate"}},
		{"failed status naming no operation", response(t, 0, kmip14.ResultStatusOperationFailed, kmip14.ResultReasonItemNotFound, nil),
			[]string{"Get failed", "reason=ItemNotFound"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeResponse(kmip14.OperationGet, tc.msg)
			if err == nil {
				t.Fatal("decodeResponse: nil error, want one")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("decodeResponse: error %q does not name %q", err, w)
				}
			}
			var st *StatusError
			if isStatus := errors.As(err, &st); isStatus != strings.HasPrefix(tc.name, "failed status") || isStatus && st.Reason != kmip14.ResultReasonItemNotFound {
				t.Fatalf("decodeResponse: error %v is a StatusError %v (%+v), want one with reason ItemNotFound only for a failed status", err, isStatus, st)
			}
		})
	}
}

func TestDecodeSymmetricKey(t *testing.T) {
	prof.Watch(t, prof.Options{})
	material := bytes.Repeat([]byte{0xA7}, 32)
	got, err := decodeSymmetricKey("uid-1", getPayload(t, kmip14.ObjectTypeSymmetricKey, material))
	if err != nil || !bytes.Equal(got, material) {
		t.Fatalf("decodeSymmetricKey: got %x, %v; want %x", got, err, material)
	}

	if _, err := decodeSymmetricKey("uid-1", getPayload(t, kmip14.ObjectTypeSymmetricKey, make([]byte, 16))); !errors.Is(err, ErrKeyShape) {
		t.Fatalf("decodeSymmetricKey of a 16-byte key: error %v, want ErrKeyShape", err)
	}
	// A key block may leave the algorithm to its Key Value's attributes.
	for name, kb := range map[string]func(*kmip.KeyBlock){
		"no algorithm": func(kb *kmip.KeyBlock) { kb.CryptographicAlgorithm = 0 },
		"algorithm in the Key Value": func(kb *kmip.KeyBlock) {
			kb.CryptographicAlgorithm = 0
			kb.KeyValue.Attribute = []kmip.Attribute{kmip.NewAttributeFromTag(kmip14.TagCryptographicAlgorithm, 0, kmip14.CryptographicAlgorithmAES)}
		},
	} {
		if got, err := decodeSymmetricKey("uid-1", symmetric(t, kb)); err != nil || !bytes.Equal(got, material) {
			t.Fatalf("decodeSymmetricKey of a key block with %s: got %x, %v; want %x", name, got, err, material)
		}
	}

	// A key of the wrong kind is ErrKeyShape and an answer about another UID
	// ErrReplyUID; a malformed answer is neither.
	for _, tc := range []struct {
		name string
		raw  ttlv.TTLV
		want string
		is   error
	}{
		{"not a symmetric key", getPayload(t, kmip14.ObjectTypeSecretData, material), "is not a symmetric key", ErrKeyShape},
		{"no SymmetricKey", getPayload(t, kmip14.ObjectTypeSymmetricKey, nil), "missing SymmetricKey", nil},
		{"another UID", getPayloadOf(t, kmip.GetResponsePayload{ObjectType: kmip14.ObjectTypeSymmetricKey, UniqueIdentifier: "uid-2",
			SymmetricKey: &kmip.SymmetricKey{KeyBlock: rawAES(material)}}), `names UID "uid-2"`, ErrReplyUID},
		{"not Raw", symmetric(t, func(kb *kmip.KeyBlock) { kb.KeyFormatType = kmip14.KeyFormatTypeTransparentSymmetricKey }), "want Raw", ErrKeyShape},
		{"wrapped", symmetric(t, func(kb *kmip.KeyBlock) {
			kb.KeyWrappingData = &kmip.KeyWrappingData{WrappingMethod: kmip14.WrappingMethodEncrypt}
		}), "is wrapped", ErrKeyShape},
		{"not AES", symmetric(t, func(kb *kmip.KeyBlock) { kb.CryptographicAlgorithm = kmip14.CryptographicAlgorithmDES3 }), "want AES", ErrKeyShape},
		{"not AES in the Key Value", symmetric(t, func(kb *kmip.KeyBlock) {
			kb.CryptographicAlgorithm = 0
			kb.KeyValue.Attribute = []kmip.Attribute{kmip.NewAttributeFromTag(kmip14.TagCryptographicAlgorithm, 0, kmip14.CryptographicAlgorithmDES3)}
		}), "want AES", ErrKeyShape},
		{"algorithm attribute of another type", symmetric(t, func(kb *kmip.KeyBlock) {
			kb.KeyValue.Attribute = []kmip.Attribute{{AttributeName: kmip14.TagCryptographicAlgorithm.CanonicalName(), AttributeValue: int32(3)}}
		}), "want an enumeration", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeSymmetricKey("uid-1", tc.raw)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "uid-1") {
				t.Fatalf("decodeSymmetricKey: error %v, want one naming %q and the uid", err, tc.want)
			}
			for _, sentinel := range []error{ErrKeyShape, ErrReplyUID} {
				if errors.Is(err, sentinel) != (sentinel == tc.is) {
					t.Fatalf("decodeSymmetricKey: error %v: errors.Is(%v) = %v, want %v", err, sentinel, errors.Is(err, sentinel), sentinel == tc.is)
				}
			}
		})
	}
}

// symmetric is a Get of uid-1 whose raw AES key block of 32 bytes edit
// changes.
func symmetric(t *testing.T, edit func(*kmip.KeyBlock)) ttlv.TTLV {
	t.Helper()
	kb := rawAES(bytes.Repeat([]byte{0xA7}, 32))
	edit(&kb)
	return getPayloadOf(t, kmip.GetResponsePayload{ObjectType: kmip14.ObjectTypeSymmetricKey, UniqueIdentifier: "uid-1", SymmetricKey: &kmip.SymmetricKey{KeyBlock: kb}})
}

// stateAttrPayload is the decoded payload of a GetAttributes answering attrs.
func stateAttrPayload(t *testing.T, attrs ...kmip.Attribute) ttlv.TTLV {
	t.Helper()
	raw, err := decodeResponse(kmip14.OperationGetAttributes, response(t, kmip14.OperationGetAttributes, kmip14.ResultStatusSuccess, 0,
		getAttributesResponsePayload{UniqueIdentifier: "uid-1", Attribute: attrs}))
	if err != nil {
		t.Fatalf("decodeResponse of a GetAttributes: %v", err)
	}
	return raw
}

func TestDecodeState(t *testing.T) {
	prof.Watch(t, prof.Options{})
	got, err := decodeState("uid-1", stateAttrPayload(t,
		kmip.Attribute{AttributeName: "Name", AttributeValue: kmip.Name{NameValue: "k", NameType: kmip14.NameTypeUninterpretedTextString}},
		kmip.NewAttributeFromTag(kmip14.TagState, 0, kmip14.StateDeactivated)))
	if err != nil || got != kmip14.StateDeactivated {
		t.Fatalf("decodeState: got %v, %v; want Deactivated", got, err)
	}
	// The answer about another UID than the one asked for is refused.
	if _, err := decodeState("uid-2", stateAttrPayload(t, kmip.NewAttributeFromTag(kmip14.TagState, 0, kmip14.StateActive))); !errors.Is(err, ErrReplyUID) || !strings.Contains(err.Error(), `names UID "uid-1"`) {
		t.Fatalf("decodeState of uid-2 from a response naming uid-1: error %v, want ErrReplyUID naming the UID", err)
	}
	for _, tc := range []struct {
		name string
		raw  ttlv.TTLV
		want string
	}{
		{"no State", stateAttrPayload(t), "returned no State attribute"},
		{"State of another type", stateAttrPayload(t, kmip.Attribute{AttributeName: "State", AttributeValue: "Active"}), "State attribute has unexpected go type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeState("uid-1", tc.raw); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("decodeState: error %v, want one naming %q", err, tc.want)
			}
		})
	}
}

// frame is a TTLV header declaring n value bytes, the value and its padding.
func frame(n uint32, pad int) []byte {
	f := make([]byte, headerLen+int(n)+pad)
	binary.BigEndian.PutUint32(f[4:8], n)
	for i := headerLen; i < headerLen+int(n); i++ {
		f[i] = 0xAA
	}
	return f
}

func TestReadMessage(t *testing.T) {
	prof.Watch(t, prof.Options{})
	for _, tc := range []struct {
		name string
		f    []byte
	}{
		{"padded", frame(3, 5)},
		{"aligned", frame(16, 0)},
		{"empty value", frame(0, 0)},
		{"a marshalled response", response(t, kmip14.OperationGet, kmip14.ResultStatusSuccess, 0, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A second frame follows on the same reader: the read stops at
			// the first one's end.
			next := frame(8, 0)
			r := bytes.NewReader(append(append([]byte{}, tc.f...), next...))
			got, err := readMessage(r)
			if err != nil || !bytes.Equal(got, tc.f) {
				t.Fatalf("readMessage: got %x, %v; want %x", []byte(got), err, tc.f)
			}
			if r.Len() != len(next) {
				t.Fatalf("readMessage left %d bytes, want the next frame's %d", r.Len(), len(next))
			}
		})
	}
	for _, tc := range []struct {
		name string
		in   []byte
	}{
		{"short header", []byte{0x01, 0x02}},
		{"short value", frame(16, 0)[:headerLen+4]},
		{"padding missing", frame(3, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := readMessage(bytes.NewReader(tc.in)); err == nil {
				t.Fatal("readMessage: nil error on a short read")
			}
		})
	}
}

// A length above the cap is refused before its body is allocated: the
// allocation such a claim would ask for never happens.
func TestReadMessageCap(t *testing.T) {
	prof.Watch(t, prof.Options{})
	hdr := make([]byte, headerLen)
	binary.BigEndian.PutUint32(hdr[4:8], maxMessageSize+1)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := readMessage(bytes.NewReader(hdr))
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "exceeds cap") {
		t.Fatalf("readMessage of a length above the cap: error %v, want the cap refusal", err)
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
		t.Fatalf("readMessage allocated %d bytes before refusing the length, want under 1 MiB", grew)
	}

	binary.BigEndian.PutUint32(hdr[4:8], maxMessageSize)
	if _, err := readMessage(bytes.NewReader(hdr)); err == nil || strings.Contains(err.Error(), "exceeds cap") {
		t.Fatalf("readMessage of a length at the cap: error %v, want a short read, not the cap refusal", err)
	}
}

// closedEndpoint returns the address of a listener on 127.0.0.1 closed
// before return, so a dial to it is refused.
func closedEndpoint(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return addr
}

// A dial to a closed listener fails, naming the endpoint, and the reads over
// it name the key. TestTimeout holds the bound on the call.
func TestDialClosedListener(t *testing.T) {
	prof.Watch(t, prof.Options{})
	certPEM, keyPEM := selfSigned(t)
	tlsCfg, err := TLSConfig(certPEM, keyPEM, certPEM)
	if err != nil {
		t.Fatalf("TLSConfig: %v", err)
	}
	endpoint := closedEndpoint(t)
	c := NewClient(endpoint, tlsCfg, 2*time.Second)
	if c.Endpoint() != endpoint {
		t.Fatalf("Endpoint() = %q, want %q", c.Endpoint(), endpoint)
	}
	_, getErr := c.GetSymmetricKey(context.Background(), "uid-1")
	_, stateErr := c.State(context.Background(), "uid-1")
	for name, err := range map[string]error{"GetSymmetricKey": getErr, "State": stateErr} {
		if err == nil || !strings.Contains(err.Error(), "dial "+endpoint) || !strings.Contains(err.Error(), "uid-1") {
			t.Fatalf("%s: error %v, want a dial error naming %s and the uid", name, err, endpoint)
		}
	}
}

// tlsPair returns a client and a server TLS configuration over one
// self-signed certificate, which each side trusts: the server requires the
// client's certificate and verifies it, as a KMIP server does.
func tlsPair(t *testing.T) (client, server *tls.Config) {
	t.Helper()
	certPEM, keyPEM := selfSigned(t)
	client, err := TLSConfig(certPEM, keyPEM, certPEM)
	if err != nil {
		t.Fatalf("TLSConfig: %v", err)
	}
	serverCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("server key pair: %v", err)
	}
	clientCAs := x509.NewCertPool()
	clientCAs.AppendCertsFromPEM(certPEM)
	return client, &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
		MinVersion:   tls.VersionTLS12,
	}
}

// silentListener accepts on 127.0.0.1:0 and never writes. With tlsCfg set it
// completes the TLS handshake first, so a client stalls on its request's
// answer; without it the client stalls in the handshake.
func silentListener(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			serve(conn)
			_ = conn.Close()
		}
	}()
	// Closing the accepted connections too ends a serve whose client never
	// hung up, as when the client's timeout fails.
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		<-done
	})
	return ln.Addr().String()
}

// A server that never answers costs one timeout, whether it stalls in the
// handshake or after it, and a context deadline later than the timeout does
// not extend it.
func TestTimeout(t *testing.T) {
	prof.Watch(t, prof.Options{})
	clientCfg, serverCfg := tlsPair(t)
	// Each serve reads until the client hangs up, so the client's own
	// timeout is what ends the call.
	drain := func(c net.Conn) { _, _ = io.Copy(io.Discard, c) }
	for _, tc := range []struct {
		name  string
		serve func(net.Conn)
	}{
		{"in the handshake", drain},
		{"after the handshake", func(c net.Conn) {
			tc := tls.Server(c, serverCfg)
			if tc.Handshake() == nil {
				drain(tc)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const timeout = 200 * time.Millisecond
			c := NewClient(silentListener(t, tc.serve), clientCfg, timeout)
			ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
			defer cancel()
			errc := make(chan error, 1)
			go func() {
				_, err := c.State(ctx, "uid-1")
				errc <- err
			}()
			// A bounded wait is the assertion here: no clock reaches the
			// dialer or the connection's deadline.
			select {
			case err := <-errc:
				if err == nil {
					t.Fatal("State against a silent server: nil error")
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("State against a silent server did not return within 10s, want about the %s timeout", timeout)
			}
		})
	}
}

// Cancelling the context ends a call stalled after the handshake at once,
// not at the timeout.
func TestCancelAfterHandshake(t *testing.T) {
	prof.Watch(t, prof.Options{})
	clientCfg, serverCfg := tlsPair(t)
	// The server signals once it holds the request, so the client is past
	// its write and waiting on the answer when the context is cancelled.
	gotRequest := make(chan struct{}, 1)
	endpoint := silentListener(t, func(c net.Conn) {
		tc := tls.Server(c, serverCfg)
		if _, err := readMessage(tc); err == nil {
			gotRequest <- struct{}{}
		}
		_, _ = io.Copy(io.Discard, tc)
	})
	c := NewClient(endpoint, clientCfg, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := c.State(ctx, "uid-1")
		errc <- err
	}()
	select {
	case <-gotRequest:
	case err := <-errc:
		t.Fatalf("State returned %v before the server read its request", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not receive the request within 10s")
	}
	cancel()
	// A bounded wait is the assertion here: the timeout is an hour.
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("State after cancel: nil error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("State did not return within 10s of its context's cancel, want at once")
	}
}

// GetSymmetricKey's request, as the server reads it off the wire, is a Get of
// the UID that asks for the Raw key format, so a server whose default format
// is another still answers in Raw.
func TestGetSymmetricKeyAsksForRaw(t *testing.T) {
	prof.Watch(t, prof.Options{})
	clientCfg, serverCfg := tlsPair(t)
	// The server keeps the request it read and hangs up without answering.
	requests := make(chan ttlv.TTLV, 1)
	endpoint := silentListener(t, func(c net.Conn) {
		if msg, err := readMessage(tls.Server(c, serverCfg)); err == nil {
			requests <- msg
		}
	})
	if _, err := NewClient(endpoint, clientCfg, 10*time.Second).GetSymmetricKey(context.Background(), "uid-1"); err == nil {
		t.Fatal("GetSymmetricKey against a server that hangs up: nil error")
	}
	var msg ttlv.TTLV
	select {
	case msg = <-requests:
	case <-time.After(10 * time.Second):
		t.Fatal("the server read no whole request within 10s")
	}
	var req kmip.RequestMessage
	if err := unmarshal(msg, &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	if len(req.BatchItem) != 1 || req.BatchItem[0].Operation != kmip14.OperationGet {
		t.Fatalf("request batch = %+v, want one Get item", req.BatchItem)
	}
	payload, ok := req.BatchItem[0].RequestPayload.(ttlv.TTLV)
	if !ok {
		t.Fatalf("request payload is %T, want TTLV", req.BatchItem[0].RequestPayload)
	}
	// The payload is read field by field off the wire, not through the
	// struct the client encodes with, so the test holds the KMIP tags.
	var uid string
	format := kmip14.KeyFormatType(0)
	for f := payload.ValueStructure(); f != nil; f = f.Next() {
		switch f.Tag() {
		case kmip14.TagUniqueIdentifier:
			uid = f.ValueTextString()
		case kmip14.TagKeyFormatType:
			format = kmip14.KeyFormatType(f.ValueEnumeration())
		}
	}
	if uid != "uid-1" || format != kmip14.KeyFormatTypeRaw {
		t.Fatalf("Get payload = UID %q, key format %v; want UID %q, key format %v", uid, format, "uid-1", kmip14.KeyFormatTypeRaw)
	}
}
