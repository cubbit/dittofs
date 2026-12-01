// Package kmip is the KMIP 1.4 transport the key providers share: the TLS
// setup, one request and its response over a TLS connection, the framed
// message read, and the two reads both providers make of a key the server
// holds, its material and its state.
package kmip

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/gemalto/kmip-go"
	"github.com/gemalto/kmip-go/kmip14"
	"github.com/gemalto/kmip-go/ttlv"
)

// defaultTimeout bounds one round trip when the caller names no timeout.
const defaultTimeout = 5 * time.Second

// keySize is the length of an AES-256 key, the only symmetric key the
// providers wrap under.
const keySize = 32

// ErrKeyShape reports a Get whose object is not a raw, unwrapped AES-256
// symmetric key: the one failure a caller treats as a configuration error
// rather than an unreachable key.
var ErrKeyShape = errors.New("kmip: key is not a raw, unwrapped AES-256 key")

// ErrReplyUID reports an answer about another object than the UID asked for.
// Like ErrKeyShape it is a configuration error: a server that spells the UID
// otherwise answers the same way on every retry.
var ErrReplyUID = errors.New("kmip: reply names another UID")

// StatusError is a server's answer that an operation failed: its result
// status, reason and message.
type StatusError struct {
	Op      kmip14.Operation
	Status  kmip14.ResultStatus
	Reason  kmip14.ResultReason
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("kmip: %v failed: status=%v reason=%v message=%q", e.Op, e.Status, e.Reason, e.Message)
}

// Client reaches one KMIP server. It holds no connection: each call dials
// its own.
type Client struct {
	endpoint string
	tls      *tls.Config
	timeout  time.Duration
}

// NewClient returns a client of the server at endpoint (host:port). A
// timeout of zero or less is the default of five seconds.
func NewClient(endpoint string, tlsCfg *tls.Config, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Client{endpoint: endpoint, tls: tlsCfg, timeout: timeout}
}

// Endpoint returns the host:port the client dials.
func (c *Client) Endpoint() string { return c.endpoint }

// TLSConfig builds the client's TLS configuration from PEM bytes: the client
// certificate and its key, and the CA the server's certificate must chain
// to. A CA that holds no certificate, nil included, is refused, so missing
// CA bytes never fall back to the system roots; to trust those, the CA bytes
// are a CA bundle.
func TLSConfig(clientCertPEM, clientKeyPEM, serverCAPEM []byte) (*tls.Config, error) {
	cert, err := tls.X509KeyPair(clientCertPEM, clientKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("kmip: load client cert: %w", err)
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(serverCAPEM) {
		return nil, errors.New("kmip: server CA has no PEM certs")
	}
	tlsCfg.RootCAs = pool
	return tlsCfg, nil
}

// Do opens a TLS connection to the server, sends a single-item batch
// carrying one operation under KMIP 1.4's protocol version, and returns
// that item's response payload. The connection is closed before return.
//
// ponytail: one TLS connection per call, so a cold start pays a handshake
// per unwrap. A pooled connection with a concurrency bound replaces it once
// a cold start or a master-key rotation shows the handshakes in a profile.
func (c *Client) Do(ctx context.Context, op kmip14.Operation, payload any) (ttlv.TTLV, error) {
	// The call ends at the earlier of the context's deadline and the timeout.
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	dialer := &tls.Dialer{NetDialer: &net.Dialer{}, Config: c.tls}
	conn, err := dialer.DialContext(ctx, "tcp", c.endpoint)
	if err != nil {
		return nil, fmt.Errorf("kmip: dial %s: %w", c.endpoint, err)
	}
	defer func() { _ = conn.Close() }()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("kmip: set deadline: %w", err)
	}
	// A cancelled context ends the write and read too, not only the dial.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	req := kmip.RequestMessage{
		RequestHeader: kmip.RequestHeader{
			ProtocolVersion: kmip.ProtocolVersion{ProtocolVersionMajor: 1, ProtocolVersionMinor: 4},
			BatchCount:      1,
		},
		BatchItem: []kmip.RequestBatchItem{{
			Operation:      op,
			RequestPayload: payload,
		}},
	}
	reqTTLV, err := ttlv.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("kmip: marshal %v request: %w", op, err)
	}
	if _, err := conn.Write(reqTTLV); err != nil {
		return nil, fmt.Errorf("kmip: write %v request: %w", op, err)
	}
	resp, err := readMessage(conn)
	if err != nil {
		return nil, fmt.Errorf("kmip: read %v response: %w", op, err)
	}
	return decodeResponse(op, resp)
}

// decodeResponse returns the payload of the one batch item a response
// message carries, or the failure the item reports, by its status and
// reason names. A successful item that names an operation other than op is
// refused; a failed one is its failure, since a server may leave its
// operation out.
func decodeResponse(op kmip14.Operation, msg ttlv.TTLV) (ttlv.TTLV, error) {
	var resp kmip.ResponseMessage
	if err := unmarshal(msg, &resp); err != nil {
		return nil, fmt.Errorf("kmip: unmarshal %v response: %w", op, err)
	}
	if len(resp.BatchItem) == 0 {
		return nil, fmt.Errorf("kmip: %v response has no batch items", op)
	}
	item := resp.BatchItem[0]
	if item.ResultStatus != kmip14.ResultStatusSuccess {
		return nil, &StatusError{Op: op, Status: item.ResultStatus, Reason: item.ResultReason, Message: item.ResultMessage}
	}
	if item.Operation != op {
		return nil, fmt.Errorf("kmip: %v response names operation %v", op, item.Operation)
	}
	raw, ok := item.ResponsePayload.(ttlv.TTLV)
	if !ok {
		return nil, fmt.Errorf("kmip: %v payload is not TTLV (got %T)", op, item.ResponsePayload)
	}
	return raw, nil
}

// getRequest is a Get that names the key format, which the KMIP library's
// payload cannot.
type getRequest struct {
	UniqueIdentifier string
	KeyFormatType    kmip14.KeyFormatType
}

// GetSymmetricKey asks the server for the object stored under uid in the Raw
// format and returns its key material, refusing any object that is not a raw,
// unwrapped AES-256 key with ErrKeyShape. The UID the server answers with must
// equal uid byte for byte, so uid is spelled as the server reports it.
func (c *Client) GetSymmetricKey(ctx context.Context, uid string) ([]byte, error) {
	raw, err := c.Do(ctx, kmip14.OperationGet, getRequest{UniqueIdentifier: uid, KeyFormatType: kmip14.KeyFormatTypeRaw})
	if err != nil {
		return nil, fmt.Errorf("get key %s: %w", uid, err)
	}
	return decodeSymmetricKey(uid, raw)
}

// decodeSymmetricKey reads the key material out of a Get response payload,
// refusing a payload of another UID than uid, and with ErrKeyShape a key that
// is not a raw, unwrapped AES-256 key. A key block may leave its algorithm to
// its Key Value's attributes (KMIP 1.4 §2.1.3); only an algorithm named, in
// either place, that is not AES is refused.
func decodeSymmetricKey(uid string, raw ttlv.TTLV) ([]byte, error) {
	var payload kmip.GetResponsePayload
	if err := unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("kmip: decode Get payload of key %s: %w", uid, err)
	}
	if payload.UniqueIdentifier != uid {
		return nil, fmt.Errorf("%w: Get response of key %s names UID %q", ErrReplyUID, uid, payload.UniqueIdentifier)
	}
	if payload.ObjectType != kmip14.ObjectTypeSymmetricKey {
		return nil, fmt.Errorf("%w: key %s is not a symmetric key (got object type %v)", ErrKeyShape, uid, payload.ObjectType)
	}
	if payload.SymmetricKey == nil {
		return nil, fmt.Errorf("kmip: Get response of key %s missing SymmetricKey", uid)
	}
	kb := payload.SymmetricKey.KeyBlock
	switch {
	case kb.KeyFormatType != kmip14.KeyFormatTypeRaw:
		return nil, fmt.Errorf("%w: key %s has key format %v, want Raw", ErrKeyShape, uid, kb.KeyFormatType)
	case kb.KeyWrappingData != nil:
		return nil, fmt.Errorf("%w: key %s is wrapped", ErrKeyShape, uid)
	}
	// decision: a key that names no algorithm in either place is taken as
	// AES. KMIP 1.4 lets a key block omit it only when the Key Value carries
	// it, so accepting neither is a choice, made safe by the Raw format and
	// the 32-byte length below, which still hold the key to an AES-256 key's
	// shape. Withdraw it if a profile ever requires the server to name it.
	algs := []kmip14.CryptographicAlgorithm{kb.CryptographicAlgorithm}
	if kb.KeyValue != nil {
		for _, a := range kb.KeyValue.Attribute {
			if a.AttributeName != kmip14.TagCryptographicAlgorithm.CanonicalName() {
				continue
			}
			alg, ok := a.AttributeValue.(ttlv.EnumValue)
			if !ok {
				return nil, fmt.Errorf("kmip: key %s has an algorithm attribute of type %T, want an enumeration", uid, a.AttributeValue)
			}
			algs = append(algs, kmip14.CryptographicAlgorithm(alg))
		}
	}
	for _, alg := range algs {
		if alg != 0 && alg != kmip14.CryptographicAlgorithmAES {
			return nil, fmt.Errorf("%w: key %s has algorithm %v, want AES", ErrKeyShape, uid, alg)
		}
	}
	key, err := extractSymmetricKeyMaterial(kb.KeyValue)
	if err != nil {
		return nil, fmt.Errorf("kmip: key %s: %w", uid, err)
	}
	if len(key) != keySize {
		clear(key)
		return nil, fmt.Errorf("%w: key %q has unexpected length %d (want %d for AES-256)", ErrKeyShape, uid, len(key), keySize)
	}
	return key, nil
}

// extractSymmetricKeyMaterial copies the raw byte material out of a KMIP
// KeyValue. The library decodes ByteString KeyMaterial as []byte.
func extractSymmetricKeyMaterial(kv *kmip.KeyValue) ([]byte, error) {
	if kv == nil {
		return nil, errors.New("missing KeyValue in Get response")
	}
	switch m := kv.KeyMaterial.(type) {
	case []byte:
		out := make([]byte, len(m))
		copy(out, m)
		return out, nil
	case ttlv.TTLV:
		if m.Type() != ttlv.TypeByteString {
			return nil, fmt.Errorf("key material has unexpected type %s", m.Type())
		}
		out := make([]byte, len(m.ValueByteString()))
		copy(out, m.ValueByteString())
		return out, nil
	default:
		return nil, fmt.Errorf("key material has unexpected go type %T", m)
	}
}

// getAttributesRequestPayload and getAttributesResponsePayload carry the
// GetAttributes operation, which the KMIP library models no types for.
// GetAttributes is read-only: it reports on an object and can neither
// create nor modify one, so the client credential needs no write
// capability at the server.
type getAttributesRequestPayload struct {
	UniqueIdentifier string
	AttributeName    []string
}

type getAttributesResponsePayload struct {
	UniqueIdentifier string
	Attribute        []kmip.Attribute
}

// State reads the KMIP State attribute of the object stored under uid. The
// State is how a server says "stop using this", so a state that cannot be
// read is an error rather than an assumed Active. As with GetSymmetricKey,
// the UID the server answers with must equal uid byte for byte.
func (c *Client) State(ctx context.Context, uid string) (kmip14.State, error) {
	raw, err := c.Do(ctx, kmip14.OperationGetAttributes,
		getAttributesRequestPayload{UniqueIdentifier: uid, AttributeName: []string{kmip14.TagState.CanonicalName()}})
	if err != nil {
		return 0, fmt.Errorf("state of key %s: %w", uid, err)
	}
	return decodeState(uid, raw)
}

// decodeState reads the State attribute out of a GetAttributes response
// payload, refusing a payload of another UID than uid.
func decodeState(uid string, raw ttlv.TTLV) (kmip14.State, error) {
	stateName := kmip14.TagState.CanonicalName()
	var payload getAttributesResponsePayload
	if err := unmarshal(raw, &payload); err != nil {
		return 0, fmt.Errorf("kmip: decode GetAttributes payload of key %s: %w", uid, err)
	}
	if payload.UniqueIdentifier != uid {
		return 0, fmt.Errorf("%w: GetAttributes response of key %s names UID %q", ErrReplyUID, uid, payload.UniqueIdentifier)
	}
	for _, attr := range payload.Attribute {
		if attr.AttributeName != stateName {
			continue
		}
		value, ok := attr.AttributeValue.(ttlv.EnumValue)
		if !ok {
			return 0, fmt.Errorf("kmip: key %s State attribute has unexpected go type %T", uid, attr.AttributeValue)
		}
		return kmip14.State(value), nil
	}
	return 0, fmt.Errorf("kmip: key %s returned no State attribute", uid)
}

// maxMessageSize bounds one inbound KMIP message. Responses are kilobytes
// (a Get of a 32-byte symmetric key fits in about 512 bytes); 16 MiB is far
// above any legitimate one yet keeps a misbehaving peer from forcing an
// unbounded allocation.
const maxMessageSize = 16 * 1024 * 1024

// headerLen is a TTLV header: a 3-byte tag, a 1-byte type and a 4-byte
// length.
const headerLen = 8

// readMessage reads exactly one TTLV-framed message off r. The value after
// the header is zero-padded to an 8-byte boundary (KMIP 1.4 §9.1.1.4), so
// the message is the header, the length it declares and the padding. A
// length above maxMessageSize is refused before the body is allocated.
func readMessage(r io.Reader) (ttlv.TTLV, error) {
	var header [headerLen]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	bodyLen := binary.BigEndian.Uint32(header[4:8])
	if int64(bodyLen) > maxMessageSize {
		return nil, fmt.Errorf("kmip: message length %d exceeds cap %d", bodyLen, maxMessageSize)
	}
	pad := (8 - int(bodyLen%8)) % 8
	msg := make([]byte, headerLen+int(bodyLen)+pad)
	copy(msg, header[:])
	if _, err := io.ReadFull(r, msg[headerLen:]); err != nil {
		return nil, err
	}
	return ttlv.TTLV(msg), nil
}

// unmarshal is ttlv.Unmarshal with its panics returned as errors: the
// library panics on some malformed input, such as a byte string where a
// structure belongs, and the bytes come from the server.
func unmarshal(raw ttlv.TTLV, v any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("malformed TTLV: %v", r)
		}
	}()
	return ttlv.Unmarshal(raw, v)
}
