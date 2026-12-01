package s3fault

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// New is the package's New on the target: it signs again, with the target's
// credentials and region, every request an effect rewrote before sending it,
// so a service that validates signatures judges the rewritten request rather
// than refusing it as SignatureDoesNotMatch. A request no effect rewrote is
// sent as the client signed it.
func (t Target) New(next http.RoundTripper, fault Fault) *Transport {
	tr := New(next, fault)
	creds := maskedCredentials{t.AccessKeyID, t.SecretAccessKey}
	region := t.Region
	tr.sign = func(req *http.Request) error { return sign(req, creds, region) }
	return tr
}

// amzDate is the layout of a SigV4 request's X-Amz-Date.
const amzDate = "20060102T150405Z"

// unsignedPayload is the payload hash of a signature that covers no body.
const unsignedPayload = "UNSIGNED-PAYLOAD"

// sign replaces req's Authorization with a SigV4 signature over its headers
// as they are now, for S3 in region, at the request's own X-Amz-Date and over
// UNSIGNED-PAYLOAD, so neither the clock nor the body moves the signature. It
// changes req's header in place.
//
// decision: re-signing changes what the service authenticates, never what it
// decides: the headers the service judges the request by are the ones the
// effects left, signed as they are. Withdraw it if an effect ever rewrites a
// header the service judges the request by, such as X-Amz-Content-Sha256,
// which this signature replaces with UNSIGNED-PAYLOAD.
func sign(req *http.Request, creds aws.CredentialsProvider, region string) error {
	date := req.Header.Get("X-Amz-Date")
	if date == "" {
		return errors.New("s3fault: signing a rewritten request again: it has no X-Amz-Date to sign it at")
	}
	at, err := time.Parse(amzDate, date)
	if err != nil {
		return fmt.Errorf("s3fault: signing a rewritten request again: its X-Amz-Date %q: %w", date, err)
	}
	c, err := creds.Retrieve(req.Context())
	if err != nil {
		return fmt.Errorf("s3fault: signing a rewritten request again: %w", err)
	}
	req.Header.Del("Authorization")
	req.Header.Set("X-Amz-Content-Sha256", unsignedPayload)
	// S3 signs the path as sent, escaped once, as the SDK's own S3 client does.
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	return signer.SignHTTP(req.Context(), c, req, unsignedPayload, "s3", region, at)
}
