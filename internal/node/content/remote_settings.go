package content

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cubbit/dittofs/internal/bytesize"
	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/s3"
	"github.com/cubbit/dittofs/pkg/settings"
)

// remoteSettings is a remote store's section (RFC 13 Appendix B): the S3
// profile's own settings, the transform chain and the material provider,
// beside the two fields s3 may not type, the credential's reference and the
// block target, whose range is the carver's.
type remoteSettings struct {
	s3.Settings
	transformSettings
	// Credential names the sealed secret holding the access key and the
	// secret; a plaintext in its place is refused before Validate runs.
	Credential entity.SecretRef `json:"credential" class:"live" location:"store"`
	// BlockTarget is the carried bytes per block, read with RFC 13's size
	// grammar ("8MiB").
	BlockTarget bytesize.ByteSize `json:"block_target" class:"next write"`
}

// Validate refuses what s3.Settings.Validate refuses and a block target
// outside the carver's range, never clamping it (RFC 2 §5.2). It never prints
// the credential's reference.
func (r remoteSettings) Validate() error {
	if err := r.Settings.Validate(); err != nil {
		return err
	}
	if err := r.transformSettings.Validate(); err != nil {
		return err
	}
	if n := r.BlockTarget.Uint64(); n < carver.MinBlockTarget || n > carver.MaxBlockTarget {
		return fmt.Errorf("block_target: %d bytes is outside %d to %d bytes", n, carver.MinBlockTarget, carver.MaxBlockTarget)
	}
	return nil
}

// formatVersion is a namespace's block format version to write (RFC 4 §3.5,
// RFC 13 §5.4).
type formatVersion struct {
	Version uint8 `json:"version" class:"next write"`
}

// Validate refuses version 0, which no codec reads. A version above the
// node's range is the format version gate's to refuse, as
// ErrFormatVersion, after Validate.
func (f formatVersion) Validate() error {
	if f.Version == 0 {
		return fmt.Errorf("block format version 0 is not one any codec reads")
	}
	return nil
}

// remoteDefault is the remote store section's defaults (RFC 13 Appendix B).
var remoteDefault = remoteSettings{
	Settings:    s3.Settings{Region: "us-east-1", StorageClass: "STANDARD"},
	BlockTarget: 4 * bytesize.MiB,
}

// Sections is the remote tier's settings sections, for the node's table
// (RFC 13 Appendix B): the remote store's, and the namespace's prefix, block
// format version and encrypts, each a section of one key of its own, since a
// key belongs to the section with the longest prefix. keys answers the remote
// section's checks that read a store's key records.
func Sections(keys *Keys) []settings.Section {
	return []settings.Section{
		settings.Of("remote", settings.At(entity.ScopeRemote), remoteDefault,
			settings.Required("Endpoint", "Credential", "Bucket", "Materials"),
			settings.SecretRef("Credential", entity.SecretRemoteCredential),
			settings.SecretRef("KMIPClientKey", entity.SecretKey),
			settings.CheckTx(keys.check)),
		settings.Of(keyNamespacePrefix, settings.At(entity.ScopeNamespace), s3.NamespaceSettings{},
			settings.SelfKey(), settings.Required("Prefix")),
		// decision: the default is version 1, a constant, not the newest
		// version this binary reads: a default that followed the binary
		// would make one that learns version 2 write it at once on every
		// namespace that never set the key, and a new binary keeps writing
		// the version already written until the control plane raises it
		// (RFC 13 §5.5). With one version the two read the same. When a
		// second version lands, the default becomes the installation's
		// active block format version, read from its installation record.
		settings.Of("remote.block_format_version", settings.At(entity.ScopeNamespace),
			formatVersion{Version: 1}, settings.SelfKey(), settings.FormatVersion("Version")),
		// Required with no default: a namespace states whether it encrypts
		// at its creation, and the bound gate refuses every change after.
		//
		// decision: a removal of the key is answered 400 required, not 409
		// bound_setting: the section's required check refuses it before the
		// bound gate is reached, and either refusal keeps the row, so the
		// namespace can neither start nor stop encrypting. Only a change of
		// the value reaches the gate. Route a removal to the bound gate first
		// if a client must tell a bound key's removal from any other
		// missing required key.
		settings.Of(KeyEncrypts, settings.At(entity.ScopeNamespace), encryptsSetting{},
			settings.SelfKey(), settings.Required("Encrypts")),
	}
}

// credentialFields are a remote credential's two names, in the order
// ParseCredential returns their values.
var credentialFields = [2]string{"access_key_id", "secret_access_key"}

// ParseCredential reads a remote store credential's value (RFC 13 §7): one
// JSON object with exactly the two names access_key_id and
// secret_access_key, matched case-sensitively, each once and a non-empty
// string, and nothing but whitespace after it. Its error names the missing,
// empty or repeated field, or says the value holds another field or is not
// such an object, and never holds the value, a field name outside the two or
// the decoder's text, any of which could carry the key or the secret.
//
// ponytail: the decoder copies value into its buffer and the two results are
// strings, none of which a caller can clear, so a caller's clear of value
// leaves those copies to the collector. Scan value in place, returning
// slices of it, when a credential must leave no copy behind.
func ParseCredential(value []byte) (accessKeyID, secretAccessKey string, err error) {
	notObject := errors.New("remote credential: the value is not a JSON object of access_key_id and secret_access_key")
	// The decoder would replace invalid UTF-8 with U+FFFD and accept a
	// credential other than the one given.
	if !utf8.Valid(value) {
		return "", "", errors.New("remote credential: the value is not valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(value))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return "", "", notObject
	}

	var got [2]string // a value is never empty once stored, so "" is unseen
	for dec.More() {
		t, err := dec.Token()
		name, ok := t.(string)
		if err != nil || !ok {
			return "", "", notObject
		}

		i := 0
		for i < len(credentialFields) && credentialFields[i] != name {
			i++
		}
		if i == len(credentialFields) {
			return "", "", errors.New("remote credential: holds a field other than access_key_id and secret_access_key")
		}
		if got[i] != "" {
			return "", "", fmt.Errorf("remote credential: %s is given twice", name)
		}

		t, err = dec.Token()
		v, ok := t.(string)
		switch {
		case err != nil:
			return "", "", notObject
		case !ok:
			return "", "", fmt.Errorf("remote credential: %s is not a string", name)
		case v == "":
			return "", "", fmt.Errorf("remote credential: %s is empty", name)
		case strings.ContainsRune(v, utf8.RuneError):
			// A lone surrogate escape decodes to U+FFFD, so a decoded U+FFFD
			// may stand for a character the value never held.
			return "", "", fmt.Errorf("remote credential: %s holds U+FFFD or a lone surrogate", name)
		case strings.ContainsFunc(v, unicode.IsControl):
			// A key or secret holding one, a trailing newline say, is a
			// configuration mistake no request can carry.
			return "", "", fmt.Errorf("remote credential: %s holds a control character", name)
		}
		got[i] = v
	}

	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return "", "", notObject
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", "", errors.New("remote credential: holds something after the object")
	}
	for i, v := range got {
		if v == "" {
			return "", "", fmt.Errorf("remote credential: %s is missing", credentialFields[i])
		}
	}

	return got[0], got[1], nil
}

// clientConfig is a store configuration's client configuration (RFC 4 C.3)
// from its settings and its credential's unsealed value: the settings judged
// again, as at start, and the credential parsed again, as at its seal, each
// refusal wrapping remote.ErrInvalid. limit is the client's connection limit
// and maxBlock the largest block the store is put, pool.PutLimit, both judged by
// s3.NewClient. The result carries the credential in plain text, so a caller
// must hand it straight to s3.NewClient and never keep it in a field.
func clientConfig(s remoteSettings, credential []byte, limit int, maxBlock int64) (s3.ClientConfig, error) {
	if err := s.Validate(); err != nil {
		return s3.ClientConfig{}, fmt.Errorf("remote: %w: %w", err, remote.ErrInvalid)
	}

	key, secret, err := ParseCredential(credential)
	if err != nil {
		return s3.ClientConfig{}, fmt.Errorf("%w: %w", err, remote.ErrInvalid)
	}

	// Validate has refused any block that is not a certificate that parses.
	// The pool is built from each parsed block rather than by
	// AppendCertsFromPEM, which drops a block carrying PEM headers silently.
	var roots *x509.CertPool
	if s.TrustRoots != "" {
		roots = x509.NewCertPool()
		for rest := []byte(s.TrustRoots); ; {
			var b *pem.Block
			if b, rest = pem.Decode(rest); b == nil {
				break
			}
			c, err := x509.ParseCertificate(b.Bytes)
			if err != nil {
				return s3.ClientConfig{}, fmt.Errorf("remote: trust_roots: a block is not a certificate that parses: %w", remote.ErrInvalid)
			}
			roots.AddCert(c)
		}
	}

	return s3.ClientConfig{
		Endpoint:        s.Endpoint,
		Region:          s.Region,
		Bucket:          s.Bucket,
		StorageClass:    s.StorageClass,
		AccessKeyID:     key,
		SecretAccessKey: secret,
		TrustRoots:      roots,
		Limit:           limit,
		MaxBlockSize:    maxBlock,
	}, nil
}
