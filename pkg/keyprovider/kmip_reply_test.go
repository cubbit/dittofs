package keyprovider

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	gokmip "github.com/gemalto/kmip-go"
	"github.com/gemalto/kmip-go/kmip14"
	"github.com/gemalto/kmip-go/ttlv"

	"github.com/cubbit/dittofs/internal/kmip"
	"github.com/cubbit/dittofs/internal/prof"
)

// stateReply is a GetAttributes response payload, which the KMIP library
// models no type for.
type stateReply struct {
	UniqueIdentifier string
	Attribute        []gokmip.Attribute
}

// A retired key whose GetAttributes the server answers under another UID
// fails the start, as a configuration error, rather than being skipped: the
// current key loads, then the retired key's state read is refused.
func TestKMIP_RetiredKeyAnsweredUnderAnotherUIDFailsStart(t *testing.T) {
	prof.Watch(t, prof.Options{})
	certPath, keyPath, serverCert := writeLoopbackCert(t, t.TempDir())

	active := gokmip.NewAttributeFromTag(kmip14.TagState, 0, kmip14.StateActive)
	// One connection per call, in the order newKMIPProvider makes them.
	replies := []struct {
		op      kmip14.Operation
		payload any
	}{
		{kmip14.OperationGetAttributes, stateReply{UniqueIdentifier: "current", Attribute: []gokmip.Attribute{active}}},
		{kmip14.OperationGet, gokmip.GetResponsePayload{ObjectType: kmip14.ObjectTypeSymmetricKey, UniqueIdentifier: "current",
			SymmetricKey: &gokmip.SymmetricKey{KeyBlock: gokmip.KeyBlock{
				KeyFormatType:          kmip14.KeyFormatTypeRaw,
				KeyValue:               &gokmip.KeyValue{KeyMaterial: bytes.Repeat([]byte{0xA7}, 32)},
				CryptographicAlgorithm: kmip14.CryptographicAlgorithmAES,
				CryptographicLength:    256,
			}}}},
		{kmip14.OperationGetAttributes, stateReply{UniqueIdentifier: "RETIRED", Attribute: []gokmip.Attribute{active}}},
	}
	var msgs [][]byte
	for _, r := range replies {
		raw, err := ttlv.Marshal(gokmip.ResponseMessage{
			ResponseHeader: gokmip.ResponseHeader{
				ProtocolVersion: gokmip.ProtocolVersion{ProtocolVersionMajor: 1, ProtocolVersionMinor: 4},
				TimeStamp:       time.Now(),
				BatchCount:      1,
			},
			BatchItem: []gokmip.ResponseBatchItem{{Operation: r.op, ResultStatus: kmip14.ResultStatusSuccess, ResponsePayload: r.payload}},
		})
		if err != nil {
			t.Fatalf("marshal %v response: %v", r.op, err)
		}
		msgs = append(msgs, raw)
	}
	endpoint := replyingServer(t, &tls.Config{Certificates: []tls.Certificate{serverCert}, MinVersion: tls.VersionTLS12}, msgs)

	_, err := newKMIPProvider(context.Background(), Config{
		Kind: KindKMIP, Endpoint: endpoint, KeyUID: "current", RetiredKeyUIDs: []string{"retired"},
		ClientCert: certPath, ClientKey: keyPath, ServerCA: certPath,
	})
	if !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, kmip.ErrReplyUID) {
		t.Fatalf("newKMIPProvider with a retired key answered under another UID: error %v, want ErrInvalidConfig wrapping ErrReplyUID", err)
	}
}

// replyingServer serves TLS on 127.0.0.1:0 and answers the nth connection's
// one request with msgs[n], closing every connection after it.
func replyingServer(t *testing.T, cfg *tls.Config, msgs [][]byte) string {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, msg := range msgs {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			// A TTLV message is an 8-byte header whose last 4 bytes are the
			// value's length.
			var hdr [8]byte
			if _, err := io.ReadFull(conn, hdr[:]); err == nil {
				if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint32(hdr[4:]))); err == nil {
					_, _ = conn.Write(msg)
				}
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().String()
}

// writeLoopbackCert writes a self-signed certificate valid for 127.0.0.1,
// which serves as the client's certificate, the server's and the server CA.
func writeLoopbackCert(t *testing.T, dir string) (certPath, keyPath string, cert tls.Certificate) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	certPath, keyPath = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	cert, err = tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("load key pair: %v", err)
	}
	return certPath, keyPath, cert
}
