package s3fault

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// New is the package's New on the target: it signs again, with the target's
// credentials, every request whose headers an effect changed before sending
// it, so a service that validates signatures judges the rewritten request
// rather than refusing it as SignatureDoesNotMatch. A request whose headers
// are as the client built them is sent with the client's own signature.
func (t Target) New(next http.RoundTripper, fault Fault) *Transport {
	tr := New(next, fault)
	creds := maskedCredentials{t.AccessKeyID, t.SecretAccessKey}
	tr.sign = func(req *http.Request) error { return sign(req, creds) }
	return tr
}

// amzDate is the layout of a SigV4 request's X-Amz-Date.
const amzDate = "20060102T150405Z"

// unsignedPayload is the payload hash of a signature that covers no body.
const unsignedPayload = "UNSIGNED-PAYLOAD"

// sign replaces req's Authorization with a SigV4 signature over its headers
// as they are now, under the access key, region and service the client
// signed it with, at the request's own X-Amz-Date and over UNSIGNED-PAYLOAD,
// so neither the clock nor the body moves the signature. It refuses a request
// the client signed as anyone but creds' access key, for any service but s3,
// or over a streaming payload, whose chunks carry signatures of their own. It
// changes req's header only when it signs.
//
// decision: re-signing never changes who is authenticated or the scope, and
// refuses to sign under another, but the new signature no longer covers the
// body: the service judges the body only by Content-MD5 and the
// x-amz-checksum-* headers. That holds because every client of these rows,
// the store's and the tests' own, already signs over UNSIGNED-PAYLOAD, and
// only a request whose headers an effect changed is signed again. Withdraw it
// if a row's client hashes its payload and an effect both changes a header
// and alters the body.
func sign(req *http.Request, creds aws.CredentialsProvider) error {
	date := req.Header.Get("X-Amz-Date")
	if date == "" {
		return errors.New("s3fault: signing a rewritten request again: it has no X-Amz-Date to sign it at")
	}
	at, err := time.Parse(amzDate, date)
	if err != nil {
		return fmt.Errorf("s3fault: signing a rewritten request again: its X-Amz-Date %q: %w", date, err)
	}
	if h := req.Header.Get("X-Amz-Content-Sha256"); strings.HasPrefix(h, "STREAMING-") {
		return fmt.Errorf("s3fault: signing a rewritten request again: its payload is %s, signed chunk by chunk", h)
	}
	id, scopeDate, region, service, err := credentialScope(req.Header.Get("Authorization"))
	if err != nil {
		return fmt.Errorf("s3fault: signing a rewritten request again: %w", err)
	}
	c, err := creds.Retrieve(req.Context())
	if err != nil {
		return fmt.Errorf("s3fault: signing a rewritten request again: %w", err)
	}
	switch {
	case id != c.AccessKeyID:
		return errors.New("s3fault: signing a rewritten request again: the client signed it with another access key than the target's")
	case service != "s3":
		return fmt.Errorf("s3fault: signing a rewritten request again: the client signed it for the service %q, not s3", service)
	case scopeDate != at.Format("20060102"):
		return fmt.Errorf("s3fault: signing a rewritten request again: its scope's date %s is not its X-Amz-Date's day", scopeDate)
	}
	req.Header.Del("Authorization")
	req.Header.Set("X-Amz-Content-Sha256", unsignedPayload)
	// S3 signs the path as sent, escaped once, as the SDK's own S3 client does.
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	return signer.SignHTTP(req.Context(), c, req, unsignedPayload, service, region, at)
}

// credentialScope is the access key ID, date, region and service of a SigV4
// Authorization's Credential=<id>/<date>/<region>/<service>/aws4_request.
func credentialScope(auth string) (id, date, region, service string, err error) {
	_, rest, ok := strings.Cut(auth, "Credential=")
	if !ok || !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return "", "", "", "", errors.New("the client did not sign it with SigV4")
	}
	cred, _, _ := strings.Cut(rest, ",")
	parts := strings.Split(cred, "/")
	if len(parts) != 5 || parts[0] == "" || parts[4] != "aws4_request" {
		// The credential holds the access key ID, which no error names.
		return "", "", "", "", errors.New("its Authorization's credential is not <id>/<date>/<region>/<service>/aws4_request")
	}
	return parts[0], parts[1], parts[2], parts[3], nil
}
