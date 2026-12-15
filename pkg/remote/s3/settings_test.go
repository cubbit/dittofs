package s3

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/cubbit/dittofs/pkg/remote"
)

// testCert is a PEM CERTIFICATE block of a self-signed certificate, built
// from a fixed key seed.
func testCert(t *testing.T) string {
	t.Helper()
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test root"},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Unix(0, 0).Add(100 * 365 * 24 * time.Hour),
		IsCA:         true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// good is a Settings every rule accepts.
func good() Settings {
	return Settings{Endpoint: "https://s3.example.com", Region: "us-east-1", Bucket: "dittofs-data", StorageClass: "STANDARD"}
}

// Validate, the call the control plane makes, refuses each broken field
// beside an accepted neighbour, naming the field and the rule.
func TestSettingsValidate(t *testing.T) {
	cert := testCert(t)
	// corrupted is cert with one base64 character of its body replaced by a
	// character outside the alphabet, so pem.Decode drops the block.
	lines := strings.Split(cert, "\n")
	lines[1] = "*" + lines[1][1:]
	corrupted := strings.Join(lines, "\n")
	// badDER is a well-formed PEM CERTIFICATE block whose bytes are no
	// certificate.
	badDER := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not a certificate")}))
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("k")}))

	cases := []struct {
		name string
		edit func(*Settings)
		want []string // substrings of the error; nil is accepted
	}{
		{"defaults", func(*Settings) {}, nil},
		{"https with a port and a path", func(s *Settings) { s.Endpoint = "https://s3.example.com:9000/x" }, nil},
		{"http endpoint", func(s *Settings) { s.Endpoint = "http://s3.example.com" }, []string{"endpoint", "not https"}},
		{"no scheme", func(s *Settings) { s.Endpoint = "s3.example.com" }, []string{"endpoint", "not https"}},
		{"host-less endpoint", func(s *Settings) { s.Endpoint = "https://" }, []string{"endpoint", "no host"}},
		{"endpoint with user info", func(s *Settings) { s.Endpoint = "https://user:pw@s3.example.com" }, []string{"endpoint", "holds an @"}},
		{"endpoint with a secret after a slash", func(s *Settings) { s.Endpoint = "https://user:/pw@s3.example.com" }, []string{"endpoint", "holds an @"}},
		{"endpoint with an IPv6 zone", func(s *Settings) { s.Endpoint = "https://[fe80::1%25eth0]/" }, []string{"endpoint", "holds a % in its host"}},
		{"endpoint with an empty port", func(s *Settings) { s.Endpoint = "https://host:/x" }, []string{"endpoint", "empty port"}},
		{"endpoint with a query", func(s *Settings) { s.Endpoint = "https://s3.example.com/?X-Amz-Signature=s" }, []string{"endpoint", "query"}},
		{"endpoint with an empty query", func(s *Settings) { s.Endpoint = "https://s3.example.com?" }, []string{"endpoint", "query"}},
		{"endpoint with a fragment", func(s *Settings) { s.Endpoint = "https://s3.example.com/#f" }, []string{"endpoint", "fragment"}},
		{"endpoint with an empty fragment", func(s *Settings) { s.Endpoint = "https://s3.example.com#" }, []string{"endpoint", "fragment"}},
		{"port only endpoint", func(s *Settings) { s.Endpoint = "https://:443" }, []string{"endpoint", "no host"}},
		{"unparsable endpoint", func(s *Settings) { s.Endpoint = "https://exa mple.com\x7f" }, []string{"endpoint", "not a URL"}},
		{"empty endpoint", func(s *Settings) { s.Endpoint = "" }, []string{"endpoint", "not https"}},
		{"other region", func(s *Settings) { s.Region = "eu-west-1" }, nil},
		{"empty region", func(s *Settings) { s.Region = "" }, []string{"region", "empty"}},
		{"empty bucket", func(s *Settings) { s.Bucket = "" }, []string{"bucket", "empty"}},
		{"upper-case bucket", func(s *Settings) { s.Bucket = "Dittofs-data" }, []string{"bucket", "other than a lower-case letter"}},
		{"empty storage class", func(s *Settings) { s.StorageClass = "" }, []string{"storage_class", "empty"}},
		{"lower-case class", func(s *Settings) { s.StorageClass = "standard" }, []string{"storage_class", "no restore"}},
		{"one trust root", func(s *Settings) { s.TrustRoots = cert }, nil},
		{"trust root with CRLF line ends", func(s *Settings) { s.TrustRoots = strings.ReplaceAll(cert, "\n", "\r\n") }, nil},
		{"two trust roots with whitespace", func(s *Settings) { s.TrustRoots = "\n" + cert + "\n\n" + cert + "  \n" }, nil},
		{"trust roots of whitespace", func(s *Settings) { s.TrustRoots = " \n" }, []string{"trust_roots", "no certificate"}},
		{"trust roots of plain text", func(s *Settings) { s.TrustRoots = "hello" }, []string{"trust_roots", "before the first block"}},
		{"good root beside a corrupted one", func(s *Settings) { s.TrustRoots = cert + corrupted }, []string{"trust_roots", "block 2", "well-formed"}},
		{"corrupted root before a good one", func(s *Settings) { s.TrustRoots = corrupted + cert }, []string{"trust_roots", "block 1", "well-formed"}},
		{"good root beside one that does not parse", func(s *Settings) { s.TrustRoots = cert + badDER }, []string{"trust_roots", "block 2", "parses"}},
		{"a block that is not a certificate", func(s *Settings) { s.TrustRoots = cert + key }, []string{"trust_roots", "block 2", `"PRIVATE KEY"`}},
		{"text left over", func(s *Settings) { s.TrustRoots = cert + "trailing" }, []string{"trust_roots", "after block 1"}},
		{"text between blocks", func(s *Settings) { s.TrustRoots = cert + "x\n" + cert }, []string{"trust_roots", "after block 1"}},
		{"unterminated block", func(s *Settings) { s.TrustRoots = strings.TrimSuffix(cert, "-----END CERTIFICATE-----\n") }, []string{"trust_roots", "block 1", "well-formed"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := good()
			c.edit(&s)
			err := s.Validate()
			if c.want == nil {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want an error naming %q", c.want)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("Validate() = %q, want it to name %q", err, w)
				}
			}
		})
	}
}

// checkBucket takes the names S3's naming rules take and refuses each rule's
// breach, naming the rule.
func TestCheckBucket(t *testing.T) {
	for _, c := range []struct {
		name string
		want string // a substring of the error; "" is accepted
	}{
		{"abc", ""},
		{strings.Repeat("a", 63), ""},
		{"my.bucket-2", ""},
		{"1.2.3", ""},
		{"zone--usw2-az1--x-s3", ""},
		{"", "empty"},
		{"ab", "2 bytes, outside S3's 3 to 63"},
		{strings.Repeat("a", 64), "64 bytes, outside S3's 3 to 63"},
		{"Bucket", "other than a lower-case letter"},
		{"my_bucket", "other than a lower-case letter"},
		{"my/bucket", "other than a lower-case letter"},
		{"my bucket", "other than a lower-case letter"},
		{"buck\u00e9t", "other than a lower-case letter"},
		{"-bucket", "start and end"},
		{"bucket.", "start and end"},
		{"my..bucket", "two dots"},
		{"192.168.5.4", "IPv4 address"},
		{"192.168.05.4", "IPv4 address"},
		{"1.2.3.4.5", ""},
		{"logs.eu.example.com", ""},
	} {
		err := checkBucket(c.name)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("checkBucket(%q) = %v, want nil", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("checkBucket(%q) = %v, want an error naming %q", c.name, err, c.want)
		}
	}
}

// Every class of RFC 4 C.1's list is accepted; the archive classes and a
// class on no list are refused.
func TestSettingsValidateStorageClass(t *testing.T) {
	for _, class := range []string{"STANDARD", "REDUCED_REDUNDANCY", "STANDARD_IA", "ONEZONE_IA",
		"INTELLIGENT_TIERING", "GLACIER_IR", "EXPRESS_ONEZONE"} {
		s := good()
		s.StorageClass = class
		if err := s.Validate(); err != nil {
			t.Errorf("Validate() with storage class %q = %v, want nil", class, err)
		}
	}
	for _, class := range []string{"GLACIER", "DEEP_ARCHIVE", "OUTPOSTS"} {
		s := good()
		s.StorageClass = class
		err := s.Validate()
		if err == nil || !strings.Contains(err.Error(), "storage_class") || !strings.Contains(err.Error(), class) ||
			!strings.Contains(err.Error(), "no restore") {
			t.Errorf("Validate() with storage class %q = %v, want a refusal naming storage_class, the class and the rule", class, err)
		}
	}
}

// No refusal of the endpoint prints it, since url.Parse's error would.
func TestSettingsValidateEndpointNotPrinted(t *testing.T) {
	for _, endpoint := range []string{"https://user:hunter2@host", "https://host/?sig=hunter2", "https://host/#hunter2", "https://hunter2\x7f", "https://:hunter2@"} {
		s := good()
		s.Endpoint = endpoint
		err := s.Validate()
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Validate() with endpoint %q = %v, want a refusal that does not print it", endpoint, err)
		}
	}
}

// No refusal of the trust roots prints the PEM text.
func TestSettingsValidateTrustRootsNotPrinted(t *testing.T) {
	cert := testCert(t)
	body := strings.Split(cert, "\n")[1]
	badDER := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not a certificate")}))
	for _, roots := range []string{cert + "x" + body, cert + badDER, body, strings.Replace(cert, "CERTIFICATE", "X"+body, 1)} {
		s := good()
		s.TrustRoots = roots
		err := s.Validate()
		if err == nil {
			t.Errorf("Validate() with trust roots %q = nil, want a refusal", roots)
			continue
		}
		for _, line := range strings.Split(roots, "\n") {
			if len(line) > 8 && !strings.HasPrefix(line, "-----") && strings.Contains(err.Error(), line) {
				t.Errorf("Validate() = %q, want it not to print the trust roots' line %q", err, line)
			}
		}
	}
}

func TestNamespaceSettingsValidate(t *testing.T) {
	cases := []struct {
		prefix string
		want   string // a substring of the error; "" is accepted
	}{
		{"", `does not end in "/"`},
		{"ns", `does not end in "/"`},
		{"ns/", ""},
		{"\xffns/", "is not valid UTF-8"},
		{"a\x00/", "holds a control character"},
		{"a\x7f/", "holds a control character"},
		{"a\uFFFE/", "holds U+FFFE or U+FFFF"},
		{"a\uFFFF/", "holds U+FFFE or U+FFFF"},
		{"a\uFFFD/", ""},
		{strings.Repeat("a", keyLimit-longestSuffix-1) + "/", ""},
		{strings.Repeat("a", keyLimit-longestSuffix) + "/", "past S3's 1024-byte key limit"},
		{"caf\u00e9/", ""},
		{"a/b/", ""},
	}
	for _, c := range cases {
		t.Run(c.prefix, func(t *testing.T) {
			err := NamespaceSettings{Prefix: c.prefix}.Validate()
			switch {
			case c.want == "" && err != nil:
				t.Errorf("Validate() with prefix %q = %v, want nil", c.prefix, err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("Validate() with prefix %q = %v, want an error naming %q", c.prefix, err, c.want)
			}
		})
	}
}

// TestLongestSuffix holds longestSuffix to the keys the store writes: a block
// key is exactly that long, and every control key is no longer.
func TestLongestSuffix(t *testing.T) {
	if got := len("blocks/" + hex.EncodeToString(make([]byte, len(remote.Name{})))); got != longestSuffix {
		t.Errorf("block key suffix is %d bytes, longestSuffix is %d", got, longestSuffix)
	}
	for r := remote.Role(1); !strings.HasPrefix(r.String(), "Role("); r++ {
		if got := len("control/" + r.String()); got > longestSuffix {
			t.Errorf("control key suffix for role %s is %d bytes, past longestSuffix %d", r, got, longestSuffix)
		}
	}
}

// The control plane and the client judge an endpoint by the same rule: each
// value Validate refuses NewClient refuses, and each it accepts NewClient
// accepts.
func TestEndpointRuleSharedWithNewClient(t *testing.T) {
	d := Deps{Logger: slog.New(slog.DiscardHandler), Recorder: &sink{}}
	for _, endpoint := range endpointCases {
		s := good()
		s.Endpoint = endpoint
		verr := s.Validate()
		c, cerr := NewClient(ClientConfig{Endpoint: endpoint, Bucket: "bucket", AccessKeyID: "AKIDFAKE", SecretAccessKey: "fake-secret", Limit: 1, MaxBlockSize: 1}, d)
		if c != nil {
			_ = c.Close()
		}
		if (verr == nil) != (cerr == nil) {
			t.Errorf("endpoint %q: Validate = %v, NewClient = %v, want both to accept or both to refuse", endpoint, verr, cerr)
		}
	}
}

// endpointCases are endpoints of every shape the endpoint rules judge.
var endpointCases = []string{
	"https://AKIA%EF%BC%9ASECRET%EF%BC%A0s3.example.com/", "https://AKIA:123456789012/", "https://s3.example.com:65535",
	"https://s3.example.com/AKIA%EF%BC%9ASECRET%EF%BC%A0b", "https://minioadmin:00012345/",
	"https://s3.example.com", "https://s3.example.com:9000/x", "http://s3.example.com", "s3.example.com", "https://",
	"https://:443", "https://user:pw@s3.example.com", "https://s3.example.com/?a=b", "https://s3.example.com?",
	"https://s3.example.com/#f", "https://s3.example.com#", "https://exa mple.com\x7f", "", "https://s3.example.com/a@b",
	"https://[fe80::1%25AKIA:SECRET]/", "https://[::1]:9000/x", "https://AKIA:/SECRET", "https://:443/KEY:SECRET",
	"https://AKIAKEYK:/SECRETSS@host", "https://s3.example.com/a%40b", "https://s3.example.com/a%40", "https://AKIA：SECRET＠s3.example.com",
}

// The control plane and the open judge a prefix by the same rule.
func TestPrefixRuleSharedWithOpen(t *testing.T) {
	c, err := NewClient(ClientConfig{Endpoint: "https://127.0.0.1:1", Bucket: "bucket", AccessKeyID: "AKIDFAKE", SecretAccessKey: "fake-secret", Limit: 1, MaxBlockSize: 1},
		Deps{Logger: slog.New(slog.DiscardHandler), Recorder: &sink{}})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	for _, prefix := range []string{"", "ns", "ns/", "\xffns/", "n\x00s/", "n\ns/", "a\x7f/", "café/", "a/b/"} {
		verr := NamespaceSettings{Prefix: prefix}.Validate()
		_, oerr := open(c, prefix, remote.Mutable, choice{})
		if (verr == nil) != (oerr == nil) {
			t.Errorf("prefix %q: Validate = %v, open = %v, want both to accept or both to refuse", prefix, verr, oerr)
		}
	}
}

// The control plane and the capability check judge a storage class by the
// same list: a class Validate accepts the check accepts when the service
// reports it, and one Validate refuses the check refuses. An empty class is
// the one divergence, on purpose: Validate refuses it written, while the
// check reads a class the service does not report as STANDARD.
func TestStorageClassRuleSharedWithJudgeClass(t *testing.T) {
	for _, class := range []string{"STANDARD", "REDUCED_REDUNDANCY", "STANDARD_IA", "ONEZONE_IA",
		"INTELLIGENT_TIERING", "GLACIER_IR", "EXPRESS_ONEZONE", "GLACIER", "DEEP_ARCHIVE", "OUTPOSTS", "standard"} {
		s := good()
		s.StorageClass = class
		verr := s.Validate()
		if judged := judgeClass(types.StorageClass(class), class); (verr == nil) != judged {
			t.Errorf("storage class %q: Validate = %v, judgeClass = %v, want both to accept or both to refuse", class, verr, judged)
		}
	}

	s := good()
	s.StorageClass = ""
	if err := s.Validate(); err == nil {
		t.Errorf("Validate with an empty storage class = nil, want a refusal")
	}
	if !judgeClass("", "STANDARD") {
		t.Errorf("judgeClass with no reported class, pinned STANDARD = false, want true: an unreported class is STANDARD")
	}
}
