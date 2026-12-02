package s3fault

import (
	"bytes"
	"crypto/md5"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// received records each request the next transport is handed, header and
// body as they reach it, and passes it on unchanged to the wrapped transport.
type received struct {
	next http.RoundTripper

	mu   sync.Mutex
	reqs []receivedRequest
}

type receivedRequest struct {
	header http.Header
	body   []byte
}

func (r *received) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		req = req.Clone(req.Context())
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	r.mu.Lock()
	r.reqs = append(r.reqs, receivedRequest{req.Header.Clone(), body})
	r.mu.Unlock()
	return r.next.RoundTrip(req)
}

func (r *received) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func (r *received) only(t *testing.T) receivedRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reqs) != 1 {
		t.Fatalf("the next transport received %d requests, want 1", len(r.reqs))
	}
	return r.reqs[0]
}

// signRig is a TLS listener standing for the service, which answers a put and
// a batch delete with success, and a client of it on the emulator's
// credentials whose transport is Target.New, on those credentials, over a
// recorder of what it sends on.
type signRig struct {
	tr     *Transport
	rec    *received
	url    string
	client *s3.Client
}

func newSignRig(t *testing.T) signRig {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`)
		}
	}))
	t.Cleanup(srv.Close)
	target := Target{Region: emulatorRegion, AccessKeyID: newSecret(emulatorKeyID), SecretAccessKey: newSecret(emulatorSecret)}
	rec := &received{next: srv.Client().Transport}
	r := signRig{tr: target.New(rec, nil), rec: rec, url: srv.URL}
	r.client = r.clientAs(emulatorKeyID)
	return r
}

// clientAs is a client of the rig's service through its transport, signing
// with the access key id.
func (r signRig) clientAs(id string) *s3.Client {
	// No payload-signing override: the SDK hashes a batch delete's body into
	// its signature, so a request signed again would show it.
	return s3.New(s3.Options{
		Region:                     emulatorRegion,
		BaseEndpoint:               aws.String(r.url),
		UsePathStyle:               true,
		Credentials:                maskedCredentials{newSecret(id), newSecret(emulatorSecret)},
		Retryer:                    aws.NopRetryer{},
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		HTTPClient:                 &http.Client{Transport: r.tr},
	})
}

// signedHeaders is the SignedHeaders list of a SigV4 Authorization.
func signedHeaders(t *testing.T, auth string) []string {
	t.Helper()
	_, rest, ok := strings.Cut(auth, "SignedHeaders=")
	if !ok {
		t.Fatalf("the Authorization %q has no SignedHeaders", auth)
	}
	list, _, _ := strings.Cut(rest, ",")
	return strings.Split(list, ";")
}

func (r signRig) put(t *testing.T, key string, body []byte) {
	t.Helper()
	sum := base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, crc32.Checksum(body, crc32.MakeTable(crc32.Castagnoli))))
	if _, err := r.client.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String("bucket"), Key: &key,
		Body: bytes.NewReader(body), ChecksumCRC32C: &sum}); err != nil {
		t.Fatalf("PutObject %s: %v", key, err)
	}
}

// A put stripped of its CRC32C is signed again: the signature the service
// receives covers the headers left, under the X-Amz-Date the client signed at.
func TestTargetNewSignsAStrippedPutAgain(t *testing.T) {
	r := newSignRig(t)
	r.tr.Inject(Rule{Op: "PutObject"}, StripHeaders("X-Amz-Checksum-Crc32c"))
	r.put(t, "key", []byte("stripped"))

	sent, got := r.tr.Requests()[0].Header, r.rec.only(t).header
	if v := got.Get("X-Amz-Checksum-Crc32c"); v != "" {
		t.Errorf("the stripped put reached the service with x-amz-checksum-crc32c %q, want none", v)
	}
	if !slices.Contains(signedHeaders(t, sent.Get("Authorization")), "x-amz-checksum-crc32c") {
		t.Fatalf("the client's own signature does not cover x-amz-checksum-crc32c: %s", sent.Get("Authorization"))
	}
	if list := signedHeaders(t, got.Get("Authorization")); slices.Contains(list, "x-amz-checksum-crc32c") {
		t.Errorf("the stripped put's signed headers %q include x-amz-checksum-crc32c, want it left out", list)
	}
	if got.Get("Authorization") == sent.Get("Authorization") {
		t.Error("the stripped put reached the service with the client's own Authorization, want it signed again")
	}
	if got.Get("X-Amz-Date") != sent.Get("X-Amz-Date") {
		t.Errorf("the stripped put's X-Amz-Date is %q, want the client's %q", got.Get("X-Amz-Date"), sent.Get("X-Amz-Date"))
	}
	if !strings.Contains(got.Get("Authorization"), "/"+sent.Get("X-Amz-Date")[:8]+"/us-east-1/s3/aws4_request") {
		t.Errorf("the stripped put's Authorization %q is not scoped to the client's date and us-east-1's s3", got.Get("Authorization"))
	}
}

// A put stripped of User-Agent, which the client sends but SigV4 does not
// sign, is signed again to the signature the SDK's own client made: same
// time, path, payload hash and signed headers, so the signature is the one a
// validating service computes.
func TestTargetNewSignsAsTheSDKDoes(t *testing.T) {
	r := newSignRig(t)
	r.tr.Inject(Rule{Op: "PutObject"}, StripHeaders("User-Agent"))
	r.put(t, "a key/with+escapes", []byte("as signed"))

	sent, got := r.tr.Requests()[0].Header, r.rec.only(t).header
	if sent.Get("X-Amz-Content-Sha256") != unsignedPayload {
		t.Fatalf("the client signed the put over %q, want UNSIGNED-PAYLOAD: the SDK's payload signing has changed, so its signature and one over UNSIGNED-PAYLOAD no longer compare", sent.Get("X-Amz-Content-Sha256"))
	}
	if sent.Get("User-Agent") == "" || got.Get("User-Agent") != "" {
		t.Fatalf("the put's User-Agent was %q as built and %q as sent, want one built and stripped", sent.Get("User-Agent"), got.Get("User-Agent"))
	}
	if got.Get("Authorization") != sent.Get("Authorization") {
		t.Errorf("a put signed again with its signed headers unchanged carries\n%s\nwant the SDK's own\n%s", got.Get("Authorization"), sent.Get("Authorization"))
	}
}

// A request the client signed with another access key than the target's is
// not signed again under the target's: it fails, and nothing reaches the
// service.
func TestTargetNewRefusesAnotherClientsRequest(t *testing.T) {
	r := newSignRig(t)
	r.tr.Inject(Rule{Op: "PutObject"}, StripHeaders("User-Agent"))
	_, err := r.clientAs("another").PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String("bucket"), Key: aws.String("key"),
		Body: bytes.NewReader([]byte("body"))})
	if err == nil || !strings.Contains(err.Error(), "another access key") {
		t.Errorf("a stripped put signed with another access key: %v, want it refused for its access key", err)
	}
	if n := r.rec.count(); n != 0 {
		t.Errorf("the service received %d requests, want none", n)
	}
}

// A flipped put body leaves its headers as the client built them, so it
// reaches the service with the client's own signature.
func TestTargetNewKeepsAFlippedPutsSignature(t *testing.T) {
	r := newSignRig(t)
	r.tr.Inject(Rule{Op: "PutObject"}, FlipByte(0))
	r.put(t, "key", []byte("flipped"))

	sent, got := r.tr.Requests()[0].Header, r.rec.only(t)
	if string(got.body) == "flipped" {
		t.Fatal("the put reached the service unflipped, want its first byte inverted")
	}
	if got.header.Get("Authorization") != sent.Get("Authorization") {
		t.Errorf("the flipped put carries Authorization\n%s\nwant the client's own\n%s", got.header.Get("Authorization"), sent.Get("Authorization"))
	}
}

// A batch delete with one key refused is signed again over its new body: the
// signature still covers Content-MD5, which is the MD5 of the body received.
// The client sends Content-MD5 alone, as the store's does, so the rewrite
// changes only that header's value.
func TestTargetNewSignsARefusedBatchAgain(t *testing.T) {
	r := newSignRig(t)
	r.tr.Inject(Rule{Op: "DeleteObjects"}, FailBatchKey("b", "AccessDenied"))
	if _, err := r.client.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{Bucket: aws.String("bucket"),
		Delete: &types.Delete{Objects: []types.ObjectIdentifier{{Key: aws.String("a")}, {Key: aws.String("b")}}}}, md5Only); err != nil {
		t.Fatalf("DeleteObjects under FailBatchKey: %v", err)
	}

	sent, got := r.tr.Requests()[0].Header, r.rec.only(t)
	if list := signedHeaders(t, got.header.Get("Authorization")); !slices.Contains(list, "content-md5") {
		t.Errorf("the rewritten batch's signed headers %q leave out content-md5, want it covered", list)
	}
	sum := md5.Sum(got.body)
	if want := base64.StdEncoding.EncodeToString(sum[:]); got.header.Get("Content-Md5") != want {
		t.Errorf("the rewritten batch's Content-MD5 is %q, want %q, the MD5 of the body received", got.header.Get("Content-Md5"), want)
	}
	if got.header.Get("Authorization") == sent.Get("Authorization") {
		t.Error("the rewritten batch reached the service with the client's own Authorization, want it signed again")
	}
	if got.header.Get("X-Amz-Date") != sent.Get("X-Amz-Date") {
		t.Errorf("the rewritten batch's X-Amz-Date is %q, want the client's %q", got.header.Get("X-Amz-Date"), sent.Get("X-Amz-Date"))
	}
}

// A batch delete that only a reply effect selects reaches the service as the
// client built it, header for header, its signature over its hashed body
// included, and its body is the one its Content-MD5 names.
func TestTargetNewSendsAnUnrewrittenRequestAsSigned(t *testing.T) {
	r := newSignRig(t)
	r.tr.Inject(Rule{Op: "PutObject"}, StripHeaders("Content-Md5"))
	r.tr.Inject(Rule{Op: "DeleteObjects"}, RecodeError("NoSuchBucket", http.StatusForbidden, "AccessDenied"))
	if _, err := r.client.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{Bucket: aws.String("bucket"),
		Delete: &types.Delete{Objects: []types.ObjectIdentifier{{Key: aws.String("a")}}}}, md5Only); err != nil {
		t.Fatalf("DeleteObjects: %v", err)
	}

	sent, got := r.tr.Requests()[0].Header, r.rec.only(t)
	if sent.Get("X-Amz-Content-Sha256") == unsignedPayload {
		t.Fatal("the client signed the batch delete over UNSIGNED-PAYLOAD, want its body hashed, so that signing it again would show")
	}
	if !maps.EqualFunc(got.header, sent, slices.Equal) {
		t.Errorf("the unrewritten batch reached the service with\n%v\nwant the client's\n%v", got.header, sent)
	}
	sum := md5.Sum(got.body)
	if want := base64.StdEncoding.EncodeToString(sum[:]); got.header.Get("Content-Md5") != want {
		t.Errorf("the unrewritten batch's body has MD5 %s, want %s, the Content-MD5 the client sent", want, got.header.Get("Content-Md5"))
	}
}

// clientAuth is an Authorization the client signed as the emulator's key on
// 2020-01-02 in eu-west-3, for the service named.
func clientAuth(service string) string {
	return "AWS4-HMAC-SHA256 Credential=" + emulatorKeyID + "/20200102/eu-west-3/" + service + "/aws4_request, SignedHeaders=host;x-amz-date, Signature=00"
}

// sign refuses what it cannot sign again as the client signed it, leaving the
// client's Authorization as it was: no X-Amz-Date or one it cannot read, a
// streaming payload, no SigV4 Authorization, another access key, another
// service, and a scope dated another day.
func TestSignRefusesWhatItCannotSignAsTheClientDid(t *testing.T) {
	ok := map[string]string{"X-Amz-Date": "20200102T030405Z", "Authorization": clientAuth("s3")}
	for _, c := range []struct {
		name, header, value string
	}{
		{"no X-Amz-Date", "X-Amz-Date", ""},
		{"an unreadable X-Amz-Date", "X-Amz-Date", "Thu, 02 Jan 2020 03:04:05 GMT"},
		{"a streaming payload", "X-Amz-Content-Sha256", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"},
		{"no Authorization", "Authorization", ""},
		{"a SigV2 Authorization", "Authorization", "AWS test:signature"},
		{"another access key", "Authorization", strings.Replace(clientAuth("s3"), emulatorKeyID+"/", "another/", 1)},
		{"another service", "Authorization", clientAuth("sts")},
		{"a scope of another day", "Authorization", strings.Replace(clientAuth("s3"), "/20200102/", "/20200103/", 1)},
	} {
		req := httptest.NewRequest(http.MethodPut, "https://s3.example/bucket/key", nil)
		for k, v := range ok {
			req.Header.Set(k, v)
		}
		if c.value == "" {
			req.Header.Del(c.header)
		} else {
			req.Header.Set(c.header, c.value)
		}
		before := req.Header.Clone()
		if err := sign(req, maskedCredentials{newSecret(emulatorKeyID), newSecret(emulatorSecret)}); err == nil {
			t.Errorf("sign of a request with %s: no error, want one", c.name)
		}
		if !maps.EqualFunc(req.Header, before, slices.Equal) {
			t.Errorf("sign refused a request with %s but changed its header to %v, want %v", c.name, req.Header, before)
		}
	}
}

// sign signs at the request's own X-Amz-Date, however long ago, over
// UNSIGNED-PAYLOAD, under the region and service of the client's scope.
func TestSignSignsAtTheRequestsOwnDateAndScope(t *testing.T) {
	req := httptest.NewRequest(http.MethodPut, "https://s3.example/bucket/key", strings.NewReader("body"))
	req.Header.Set("X-Amz-Date", "20200102T030405Z")
	req.Header.Set("X-Amz-Content-Sha256", "a hash of the body")
	req.Header.Set("Authorization", clientAuth("s3"))
	if err := sign(req, maskedCredentials{newSecret(emulatorKeyID), newSecret(emulatorSecret)}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if got := req.Header.Get("X-Amz-Date"); got != "20200102T030405Z" {
		t.Errorf("the signed request's X-Amz-Date is %q, want the request's own 20200102T030405Z", got)
	}
	if got := req.Header.Get("Authorization"); !strings.Contains(got, "Credential="+emulatorKeyID+"/20200102/eu-west-3/s3/aws4_request,") || got == clientAuth("s3") {
		t.Errorf("the signed request's Authorization %q is not a new one scoped to 20200102, eu-west-3 and s3", got)
	}
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != unsignedPayload {
		t.Errorf("the signed request's X-Amz-Content-Sha256 is %q, want %s", got, unsignedPayload)
	}
}

// shortenBody drops a body's last byte and leaves every header as it was.
type shortenBody struct{}

func (shortenBody) before(req *http.Request, _, _ string) (*http.Request, *http.Response) {
	body, err := io.ReadAll(req.Body)
	if err != nil || len(body) == 0 {
		return req, nil
	}
	req = req.Clone(req.Context())
	req.Body, req.GetBody = io.NopCloser(bytes.NewReader(body[:len(body)-1])), nil
	req.ContentLength = int64(len(body) - 1)
	return req, nil
}

func (shortenBody) after(resp *http.Response) (*http.Response, error) { return resp, nil }

// A put whose length an effect changed and whose headers it left alone is
// signed again: SigV4 signs content-length, which the header does not carry.
func TestTargetNewSignsAPutOfAnotherLengthAgain(t *testing.T) {
	r := newSignRig(t)
	r.tr.Inject(Rule{Op: "PutObject"}, shortenBody{})
	r.put(t, "key", []byte("shortened"))

	sent, got := r.tr.Requests()[0].Header, r.rec.only(t)
	if string(got.body) != "shortene" {
		t.Fatalf("the put reached the service with body %q, want %q", got.body, "shortene")
	}
	if !slices.Contains(signedHeaders(t, sent.Get("Authorization")), "content-length") {
		t.Fatalf("the client's own signature does not cover content-length: %s", sent.Get("Authorization"))
	}
	if got.header.Get("Authorization") == sent.Get("Authorization") {
		t.Error("the shortened put reached the service with the client's own Authorization, want it signed again over its new length")
	}
}
