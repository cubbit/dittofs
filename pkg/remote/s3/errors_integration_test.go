//go:build integration

package s3

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"net/http"
	"path"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/s3/s3fault"
)

const proxyHTML413 = "<html>\r\n<head><title>413 Request Entity Too Large</title></head>\r\n<body>\r\n<center><h1>413 Request Entity Too Large</h1></center>\r\n<hr><center>nginx</center>\r\n</body>\r\n</html>\r\n"

// faulted is an SDK client of target through its fault transport, applying
// effect to every call, one attempt per call; the rig; and the key of its
// object, under a fresh namespace, which holds "block bytes" under its
// CRC32C.
func faulted(t *testing.T, target targetOf, effect s3fault.Effect) (*s3.Client, *rig, string) {
	t.Helper()

	r := &rig{tg: target(t)}
	key := r.tg.Namespace(t) + "blocks/00"
	body := []byte("block bytes")
	var sum [4]byte
	binary.BigEndian.PutUint32(sum[:], crc32.Checksum(body, crc32.MakeTable(crc32.Castagnoli)))
	if _, err := r.tg.Admin.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &r.tg.Bucket, Key: &key,
		Body: bytes.NewReader(body), ChecksumCRC32C: aws.String(base64.StdEncoding.EncodeToString(sum[:]))}); err != nil {
		t.Fatalf("PutObject %s: %v", key, err)
	}

	base := r.tg.Transport.Clone()
	t.Cleanup(base.CloseIdleConnections)
	tr := r.tg.New(base, nil)
	tr.Inject(s3fault.Rule{}, effect)

	return s3.New(s3.Options{
		Region:                     r.tg.Region,
		BaseEndpoint:               aws.String(r.tg.Endpoint),
		UsePathStyle:               true,
		Credentials:                r.tg.Admin.Options().Credentials,
		RetryMaxAttempts:           1,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		HTTPClient:                 &http.Client{Transport: tr},
	}), r, key
}

// callOn runs op through the SDK against c on key of bucket.
func callOn(t *testing.T, c *s3.Client, bucket, key string, op opKind) error {
	t.Helper()

	b, k := aws.String(bucket), aws.String(key)
	switch op {
	case opPut, opPutControl:
		_, err := c.PutObject(t.Context(), &s3.PutObjectInput{Bucket: b, Key: k, Body: bytes.NewReader([]byte("x")), ContentLength: aws.Int64(1)})
		return err
	case opGet, opGetControl:
		out, err := c.GetObject(t.Context(), &s3.GetObjectInput{Bucket: b, Key: k})
		if err == nil {
			_, err = io.Copy(io.Discard, out.Body)
			_ = out.Body.Close()
		}

		return err
	case opDelete:
		_, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: b, Key: k})
		return err
	case opList:
		_, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: b, Prefix: aws.String(path.Dir(key) + "/")})
		return err
	}

	panic("no SDK call for " + op.String())
}

// fromSDK over the errors the SDK's own deserializer builds from
// representative replies, answered by s3fault in the service's place or cut
// from the service's own: the class, the cause and the code survive, and no SDK
// or network type is reachable by unwrapping.
func TestFromSDKOverRecordedReplies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		op     opKind
		effect s3fault.Effect
		want   error
		cause  remote.Cause
		code   string // the DeniedError's code
	}{
		{"an XML AccessDenied", opPut, s3fault.Answer(403, "AccessDenied", nil), nil, remote.CauseAccess, "AccessDenied"},
		{"a proxy's HTML 413 to a block put", opPut, s3fault.Answer(413, "", []byte(proxyHTML413)), nil, remote.CauseSize, ""},
		{"a proxy's HTML 413 to a control put", opPutControl, s3fault.Answer(413, "", []byte(proxyHTML413)), remote.ErrInvalid, 0, ""},
		{"a proxy's HTML 403", opGet, s3fault.Answer(403, "", []byte(proxyHTML403)), nil, remote.CauseAccess, ""},
		{"a 403 with no body", opList, s3fault.Answer(403, "", []byte{}), nil, remote.CauseAccess, ""},
		{"an XML body with no code", opPut, s3fault.Answer(403, "", []byte(`<Error><Message>m</Message></Error>`)), nil, remote.CauseAccess, ""},
		{"a missing bucket", opGet, s3fault.Answer(404, "NoSuchBucket", nil), nil, remote.CauseAccess, "NoSuchBucket"},
		{"a quota code at 400", opPut, s3fault.Answer(400, "XMinioAdminBucketQuotaExceeded", nil), nil, remote.CauseQuota, "XMinioAdminBucketQuotaExceeded"},
		{"an absent key", opGet, s3fault.Answer(404, "NoSuchKey", nil), remote.ErrNotFound, 0, ""},
		{"a slow-down", opPut, s3fault.Answer(503, "SlowDown", nil), remote.ErrThrottled, 0, ""},
		{"a bad digest", opPut, s3fault.Answer(400, "BadDigest", nil), remote.ErrCorrupt, 0, ""},
		{"an invalid range", opGet, s3fault.Answer(416, "InvalidRange", nil), remote.ErrInvalid, 0, ""},
		{"a 500 with no body", opDelete, s3fault.Answer(500, "", []byte{}), remote.ErrTransient, 0, ""},
		{"an absent key to a one-name delete", opDelete, s3fault.Answer(404, "NoSuchKey", nil), nil, 0, ""},
		{"a control get of an absent object", opGetControl, s3fault.Answer(404, "NoSuchKey", nil), remote.ErrNotFound, 0, ""},
		{"a 2xx list that does not parse", opList, s3fault.TruncateReply(40), remote.ErrTransient, 0, ""},
	} {
		c, r, key := faulted(t, s3fault.Service, tc.effect)
		err := fromSDK(t.Context(), tc.op, recorded{}, nil, callOn(t, c, r.tg.Bucket, key, tc.op))
		checkErr(t, tc.name, err, tc.want, tc.cause)
		noSDKType(t, tc.name, err)

		var d *remote.DeniedError
		if errors.As(err, &d) && d.Code != tc.code {
			t.Errorf("%s: DeniedError.Code = %q, want %q", tc.name, d.Code, tc.code)
		}
	}
}

// The SDK's checksum validation, failing as it reads a get's body whose byte
// s3fault flipped, is ErrTransient and keeps no SDK type. It needs the
// CRC32C LocalStack returns with the body.
func TestFromSDKOverAMismatchingResponseChecksum(t *testing.T) {
	c, r, key := faulted(t, s3fault.Emulator, s3fault.FlipByte(0))
	out, err := c.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &r.tg.Bucket, Key: &key, ChecksumMode: types.ChecksumModeEnabled})
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	defer func() { _ = out.Body.Close() }()

	_, err = io.Copy(io.Discard, out.Body)
	if err == nil {
		t.Fatal("the SDK read a body whose CRC32C mismatched without an error")
	}

	got := fromSDK(t.Context(), opGet, recorded{}, nil, err)
	checkErr(t, "a mismatching response checksum", got, remote.ErrTransient, 0)
	noSDKType(t, "a mismatching response checksum", got)
}
