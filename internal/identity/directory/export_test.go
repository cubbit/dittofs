package directory

import (
	"context"
	"time"

	"github.com/go-ldap/ldap/v3"
)

// DialTLSWithin is DialTLS with ceiling d in place of the package's.
func DialTLSWithin(ctx context.Context, rec Record, d time.Duration) (Conn, error) {
	return dialTLS(ctx, rec, d)
}

// SetCeiling makes d the ceiling of each later call on c, a Conn DialTLS
// returned.
func SetCeiling(c Conn, d time.Duration) { c.(*ldapConn).ceiling = d }

// Attrs is the attribute list of rec's "who holds this" question.
func Attrs(rec Record) []string { return rec.attrs() }

// SearchRequest is req as go-ldap sends it.
func SearchRequest(req Request) *ldap.SearchRequest {
	sr, _ := searchRequest(req)
	return sr
}

// SearchError is a failed search's error as Search returns it.
var SearchError = searchError

// ErrReferral is a search the directory answered with a referral.
var ErrReferral = errReferral

// Members is the client's range retrieval of the member values of the group
// at dn.
func Members(ctx context.Context, c *Client, dn string) ([]string, error) {
	return c.members(ctx, dn)
}

// Misnamed is Record.misnamed.
func (r Record) Misnamed(by Key, value []byte, e Entry) bool { return r.misnamed(by, value, e) }
