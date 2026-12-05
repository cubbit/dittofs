// Package endpoint is the one rule for the shape of an S3 endpoint that may
// hold a credential, and how such an endpoint prints. The store's settings
// and the fault package's test target both judge and print an endpoint by it.
package endpoint

import (
	"errors"
	"net/url"
	"strings"
)

// Shape parses endpoint, refusing a shape that may hold a credential
// outside its query and fragment: no host, a literal @ anywhere (user info, or
// a secret that parses as a path), an IPv6 zone, which may hold any text, or
// an empty port, which a pasted KEY:/SECRET leaves once its @host is lost.
// It returns the parsed URL beside a refusal, so a caller can judge the
// scheme first. The store's settings refuse each of these, and Shown masks
// each whole.
//
// decision: an @ is refused in the path too, though a path may legally hold
// one. Withdraw that if a supported service ever needs an @ in its endpoint's
// path.
func Shape(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	switch {
	case err != nil:
		return nil, errors.New("is not a URL")
	case u.Hostname() == "":
		return u, errors.New("names no host")
	case strings.Contains(endpoint, "@"):
		return u, errors.New("holds an @")
	case strings.Contains(u.Host, "%"):
		return u, errors.New("holds a % (an IPv6 zone)")
	case strings.HasSuffix(u.Host, ":"):
		return u, errors.New("holds an empty port")
	}
	return u, nil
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
		return masked(endpoint)
	}
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	return u.String()
}

// masked is an endpoint printed without its text: whether it is set, never
// its value.
func masked(s string) string {
	if s == "" {
		return "[unset]"
	}
	return "[masked]"
}
