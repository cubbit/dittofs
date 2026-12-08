// Package endpoint is the one rule for the shape of an S3 endpoint that may
// hold a credential, and how such an endpoint prints. The store's settings
// and the fault package's test target both judge an endpoint by Check and
// print it by Shown.
package endpoint

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// Shape parses endpoint, refusing a shape that may hold a credential
// outside its query and fragment: no host, an @ anywhere, literal or escaped
// as %40 (user info, or a secret that parses as a path), a character outside
// ASCII, as written or escaped into the host or the path (a full-width ＠ or
// ：, which no rule here sees as one), a % in the host (an IPv6 zone may hold
// any text), or an empty port or one not written as 1-65535, with no leading
// zero, which a pasted KEY:/SECRET or an all-digit KEY:SECRET leaves once its
// @host is lost. An endpoint that breaks several rules is refused by the first
// in this order.
// It returns the parsed URL beside a refusal, so a caller can judge the
// scheme first. The store's settings refuse each of these, and Shown masks
// each whole.
//
// decision: an @, escaped or not, is refused in the path too, though a path
// may legally hold one, and so is any character outside ASCII, though a host
// may be an internationalised name. Withdraw the first if a supported service
// ever needs an @ in its endpoint's path, and the second if one is ever named
// other than in ASCII (punycode is ASCII, so it passes).
func Shape(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	switch {
	case err != nil:
		return nil, errors.New("is not a URL")
	case u.Hostname() == "":
		return u, errors.New("names no host")
	case strings.Contains(endpoint, "@") || strings.Contains(endpoint, "%40"):
		return u, errors.New("holds an @")
	case strings.ContainsFunc(endpoint+u.Host+u.Path, func(r rune) bool { return r > unicode.MaxASCII }):
		return u, errors.New("holds a character outside ASCII")
	case strings.Contains(u.Host, "%"):
		return u, errors.New("holds a % in its host")
	case strings.HasSuffix(u.Host, ":"):
		return u, errors.New("holds an empty port")
	case u.Port() != "" && !validPort(u.Port()):
		return u, errors.New("holds a port not written as 1-65535")
	}
	return u, nil
}

// The TCP port range: 0 is reserved, and a port is a 16-bit number.
const (
	minPort = 1
	maxPort = 1<<16 - 1
)

// validPort reports whether p, the digits url.Parse accepted as a port, is a
// port in minPort-maxPort written with no leading zero.
func validPort(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && p[0] != '0' && n >= minPort && n <= maxPort
}

// Check refuses an endpoint that is not an https URL, one Shape refuses, and
// one carrying a query or a fragment, where a pre-signed URL names its access
// key. Its error never holds the endpoint, which url.Parse's would.
func Check(endpoint string) error {
	u, err := Shape(endpoint)
	switch {
	case u == nil:
		return err
	case u.Scheme != "https":
		return errors.New("is not https")
	case err != nil:
		return err
	case u.RawQuery != "" || u.ForceQuery:
		return errors.New("holds a query")
	case strings.Contains(endpoint, "#"):
		return errors.New("holds a fragment")
	}
	return nil
}

// Shown is an endpoint as a configuration prints it, failing closed: an
// endpoint Shape refuses prints masked whole, since its credentials
// may sit anywhere in it.
//
// decision: an endpoint Shape accepts prints its query and fragment
// dropped, which NewClient refuses and where a pre-signed URL names its access
// key; its path prints as given, since no standard credential lives in one.
// Withdraw dropping the query if an endpoint ever needs one the SDK signs: it
// would then print without a part the client sends. Withdraw printing the path
// if a credential is ever carried in one.
func Shown(endpoint string) string {
	u, err := Shape(endpoint)
	if err != nil {
		return Mask(endpoint)
	}
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	return u.String()
}

// Mask is a value printed without its text, an endpoint or a credential:
// whether it is set, never its value.
func Mask(s string) string {
	if s == "" {
		return "[unset]"
	}
	return "[masked]"
}
