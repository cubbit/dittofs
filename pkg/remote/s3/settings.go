// Package s3 is the remote store over S3 and the services compatible with it
// (RFC 4 Appendix C).
package s3

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/s3/internal/endpoint"
)

// Settings is a store configuration's settings (RFC 13 Appendix B) that the S3
// profile reads; Validate is the rule the control plane, the client and the
// check share (RFC 13 §6).
type Settings struct {
	// Endpoint is the service's URL: https and a host.
	Endpoint string `json:"endpoint" class:"live" location:"store"`
	// Region is the region requests are signed for.
	Region string `json:"region" class:"live"`
	// TrustRoots is a PEM bundle of CA certificates the client verifies the
	// endpoint against. The client dials only HTTPS and never skips
	// verification, so set it when the endpoint's certificate comes from a CA
	// the system does not trust: a private or company CA, or a self-signed
	// test endpoint. It replaces the system's roots for this store rather than
	// adding to them, so it holds every CA the endpoint's chain needs; "" uses
	// the system's roots.
	TrustRoots string `json:"trust_roots" class:"live"`
	// Bucket is the bucket every object of the store lives in.
	//
	// decision: the bucket carries the store-location tag beside its bound
	// class, so a change is refused as bound while the store holds content
	// and refused unproven while it holds none, since the location gate
	// refuses every change but a first value until the capability check can
	// prove the claim at the new bucket. That is narrower than RFC 13 §5.1,
	// which lets an empty store's bucket change; the no-content half waits on
	// the API running the check and on the namespace's claim. Region and
	// trust roots carry no tag: they change how a request to the same
	// endpoint is signed or verified, not where the content is.
	Bucket string `json:"bucket" class:"bound" location:"store"`
	// StorageClass is the class every object is written in (RFC 4 C.1).
	StorageClass string `json:"storage_class" class:"next write"`
}

// Validate refuses an endpoint endpoint.Check refuses, an empty region or
// storage class, a bucket checkBucket refuses, a storage class whose gets may
// need a restore, and trust roots checkTrustRoots refuses. Each error names the
// field and the rule, never the endpoint or the PEM text, and nothing is
// clamped or defaulted: an explicit empty value is neither the default nor a
// value.
func (s Settings) Validate() error {
	if err := endpoint.Check(s.Endpoint); err != nil {
		return fmt.Errorf("endpoint: %w", err)
	}
	if s.Region == "" {
		return errors.New("region: is empty")
	}
	if err := checkBucket(s.Bucket); err != nil {
		return fmt.Errorf("bucket: %w", err)
	}
	if s.StorageClass == "" {
		return errors.New("storage_class: is empty")
	}
	if !restoreFree(s.StorageClass) {
		return fmt.Errorf("storage_class: %q is not a class whose gets need no restore", s.StorageClass)
	}
	if err := checkTrustRoots(s.TrustRoots); err != nil {
		return fmt.Errorf("trust_roots: %w", err)
	}
	return nil
}

// NamespaceSettings is a namespace's location in the bucket (RFC 4 §4.2).
type NamespaceSettings struct {
	// Prefix is the key prefix every object of the namespace carries.
	//
	// decision: the prefix carries the store-location tag beside its bound
	// class, as the bucket does, so its change is refused on every
	// namespace: as bound while the API answers that every namespace holds
	// content, the bound gate running first, and as unproven past that. Only
	// the value written with the namespace passes. Withdraw the refusal of an
	// empty namespace's change once the API answers content per namespace
	// and the capability check proves the claim at the new prefix.
	Prefix string `json:"prefix" class:"bound" location:"store"`
}

// Validate refuses a prefix checkPrefix refuses, printing the rule alone: the
// section's one key is the prefix, and its refusal line names it.
func (s NamespaceSettings) Validate() error {
	return checkPrefix(s.Prefix)
}

// keyLimit is the longest object key S3 accepts, in bytes of UTF-8.
const keyLimit = 1024

// longestSuffix is the longest key the store writes after its prefix (RFC 4
// Appendix C.2): a block's, blocks/ and the name in hex. Control keys are
// shorter, which TestLongestSuffix holds for every role.
const longestSuffix = len("blocks/") + 2*len(remote.Name{})

// checkPrefix refuses a prefix that is empty or does not end in "/", so a
// namespace's keys never run on into a sibling's (ns/ beside ns2/). It does not
// judge whether one prefix nests inside another (a/ beside a/b/). It also
// refuses a prefix that is not valid UTF-8, holds a control character, or
// holds U+FFFE or U+FFFF: a DeleteObjects body is XML, which cannot carry
// those two, so the request would name keys other than the stored ones. And it
// refuses a prefix so long that a key under it would pass S3's key limit.
func checkPrefix(prefix string) error {
	switch {
	case !strings.HasSuffix(prefix, "/"):
		return errors.New(`does not end in "/"`)
	case !utf8.ValidString(prefix):
		return errors.New("is not valid UTF-8, which an S3 key must be")
	case strings.ContainsFunc(prefix, unicode.IsControl):
		return errors.New("holds a control character")
	case strings.ContainsAny(prefix, "\uFFFE\uFFFF"):
		return errors.New("holds U+FFFE or U+FFFF, which XML cannot carry")
	case len(prefix)+longestSuffix > keyLimit:
		return fmt.Errorf("is %d bytes, so a block key under it is %d, past S3's %d-byte key limit", len(prefix), len(prefix)+longestSuffix, keyLimit)
	}
	return nil
}

// The shortest and longest bucket name S3 accepts, in bytes.
const (
	bucketMin = 3
	bucketMax = 63
)

// checkBucket refuses a bucket name outside S3's naming rules for a general
// purpose bucket: 3 to 63 bytes of lower-case letters, digits, dots and
// hyphens, starting and ending with a letter or a digit, with no two dots in a
// row, and not formatted as an IPv4 address.
//
// decision: the names S3 reserves by prefix or suffix (xn--, sthree-,
// -s3alias, --x-s3 and the rest) are not refused. They are the service's own
// and change with it; a directory bucket, the one EXPRESS_ONEZONE lives in, is
// named with the --x-s3 suffix, and an access point's alias, which ends in
// -s3alias or --ol-s3, stands in for a bucket name. A reserved name misused
// fails at the service, as before. Refuse them here if a service's refusal of
// one is ever read as anything but a configuration mistake.
func checkBucket(name string) error {
	isAlnum := func(r rune) bool { return 'a' <= r && r <= 'z' || '0' <= r && r <= '9' }
	switch {
	case name == "":
		return errors.New("is empty")
	case len(name) < bucketMin || len(name) > bucketMax:
		return fmt.Errorf("is %d bytes, outside S3's %d to %d", len(name), bucketMin, bucketMax)
	case strings.ContainsFunc(name, func(r rune) bool { return !isAlnum(r) && r != '.' && r != '-' }):
		return errors.New("holds a character other than a lower-case letter, a digit, a dot or a hyphen")
	case !isAlnum(rune(name[0])) || !isAlnum(rune(name[len(name)-1])):
		return errors.New("does not start and end with a lower-case letter or a digit")
	case strings.Contains(name, ".."):
		return errors.New("holds two dots in a row")
	case isIPv4Shaped(name):
		return errors.New("is formatted as an IPv4 address")
	}
	return nil
}

// ipv4Groups is the dot-separated groups of digits an IPv4 address is written in.
const ipv4Groups = 4

// isIPv4Shaped reports whether name is written as an IPv4 address: four groups
// of digits, leading zeros or values past 255 included, since S3 refuses the
// shape, not only an address that parses. checkBucket has refused an empty
// group before it asks.
func isIPv4Shaped(name string) bool {
	groups := strings.Split(name, ".")
	if len(groups) != ipv4Groups {
		return false
	}
	for _, g := range groups {
		if strings.Trim(g, "0123456789") != "" {
			return false
		}
	}
	return true
}

// restoreFree reports whether class is one whose gets need no restore
// (RFC 4 C.1), matched exactly as the service spells it.
//
// decision: an allowlist, not a list of archive classes. A class a service
// adds or names its own way (OUTPOSTS, SNOW, a provider's archive class) is
// refused when written until someone shows its gets need no restore, rather
// than admitted and found archived at the first get. GLACIER and DEEP_ARCHIVE
// are off it because the store never requests a restore; INTELLIGENT_TIERING
// is on it because its own tiers need none, and its optional archive tiers are
// bucket configuration the capability check refuses. A class joins with an
// RFC 4 C.1 amendment.
func restoreFree(class string) bool {
	switch class {
	case "STANDARD", "REDUCED_REDUNDANCY", "STANDARD_IA", "ONEZONE_IA",
		"INTELLIGENT_TIERING", "GLACIER_IR", "EXPRESS_ONEZONE":
		return true
	}
	return false
}

// checkTrustRoots refuses a non-empty PEM bundle holding no certificate, a
// block that is not a CERTIFICATE, a block x509.ParseCertificate refuses, a
// block pem.Decode skipped as malformed, and non-whitespace text before,
// between or after the blocks, naming the block's position. x509's
// AppendCertsFromPEM alone accepts a bundle once any block parses and drops
// the rest silently, so a mistyped root would surface only as TLS failures.
// "" is the system's roots and passes.
func checkTrustRoots(roots string) error {
	if roots == "" {
		return nil
	}
	rest := []byte(roots)
	n := 0
	for {
		rest = bytes.TrimLeft(rest, " \t\r\n")
		if len(rest) == 0 {
			break
		}
		if !bytes.HasPrefix(rest, []byte("-----BEGIN ")) {
			if n == 0 {
				return errors.New("text before the first block is not a PEM block")
			}
			return fmt.Errorf("text after block %d is not a PEM block", n)
		}
		n++
		block, after := pem.Decode(rest)
		// pem.Decode skips a malformed block and returns the next one, so a
		// second BEGIN line inside what it consumed is a block it dropped.
		if block == nil || bytes.Contains(rest[:len(rest)-len(after)], []byte("\n-----BEGIN ")) {
			return fmt.Errorf("block %d is not a well-formed PEM block", n)
		}
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("block %d is a %q, not a CERTIFICATE", n, block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("block %d is not a certificate that parses", n)
		}
		rest = after
	}
	if n == 0 {
		return errors.New("holds no certificate")
	}
	return nil
}
