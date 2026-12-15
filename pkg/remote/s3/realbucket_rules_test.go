package s3

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/cubbit/dittofs/pkg/remote"
)

// revokePolicy is a bucket policy denying every principal action on
// resource, the keys of a bucket under a prefix, and nothing else. It names object keys only, so the
// credential that sets it still reaches every other prefix, and the policy and
// the bucket stay its to delete.
//
// decision: the policy is Deny-only, with no statement allowing the test's own
// principal everything on the bucket, because the variables naming the service
// do not name the credential's principal, whose form is the service's own. A
// service that denies whatever a policy does not allow therefore denies the
// neighbouring prefix too, and its row skips; on such a service the policy's
// own deletion, and the bucket's, may be refused too, which the row's and
// the bucket's cleanups report. Add the allow once a variable names the
// principal, or a service the row must run on denies by default.
func revokePolicy(resource, action string) string {
	return fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":%q,"Resource":%q}]}`,
		action, resource)
}

// arnResource is the keys under prefix in bucket, as AWS's ARN names them.
func arnResource(bucket, prefix string) string { return "arn:aws:s3:::" + bucket + "/" + prefix + "*" }

// encryptionVerdict is what Open on a bucket under default encryption def must
// do, from what was measured on that bucket after def was set: ch, step 1's
// choice there, and etagIsMD5, whether a put under def answered the content
// MD5 as its ETag. A step 1 that proved nothing, or proved the ETag where the
// measured ETag is not the MD5, refuses naming put_integrity; the second
// fails the row when the open opens, since the check and the measurement then
// disagree. Under the ETag, a default other than AES256 refuses naming
// encryption. The rule is stated here rather than read from judgeEncryption,
// so a wrong judgement fails the row.
//
// decision: under the ETag, a default other than AES256 refuses naming
// encryption even where the ETag measured on the bucket is the MD5: the
// defaults RFC 4 C.1 names as breaking the ETag, a KMS key or a customer's
// key, are refused by their algorithm, which fails closed and costs only a
// service whose KMS default keeps the MD5. Make this branch follow etagIsMD5
// if the check is changed to judge by the measured ETag.
func encryptionVerdict(ch choice, def *types.ServerSideEncryptionConfiguration, etagIsMD5 bool) (opens bool, named feature) {
	switch {
	case !ch.proved, ch.sum == remote.ChecksumNone && !etagIsMD5:
		return false, featPutIntegrity
	case ch.sum == remote.ChecksumNone && def != nil && slices.ContainsFunc(def.Rules, func(r types.ServerSideEncryptionRule) bool {
		d := r.ApplyServerSideEncryptionByDefault
		return d != nil && d.SSEAlgorithm != types.ServerSideEncryptionAes256
	}):
		return false, featEncryption
	}

	return true, 0
}

func TestRevokePolicyDeniesOnlyThePrefix(t *testing.T) {
	p := revokePolicy(arnResource("b", "ns/"), "s3:PutObject")
	for _, want := range []string{`"Effect":"Deny"`, `"Action":"s3:PutObject"`, `"Resource":"arn:aws:s3:::b/ns/*"`} {
		if !strings.Contains(p, want) {
			t.Errorf("policy %s lacks %s", p, want)
		}
	}
}

func TestEncryptionVerdictFollowsTheMeasurement(t *testing.T) {
	kms := &types.ServerSideEncryptionConfiguration{Rules: []types.ServerSideEncryptionRule{{
		ApplyServerSideEncryptionByDefault: &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAwsKms},
	}}}
	etag := choice{proved: true, sum: remote.ChecksumNone}
	for _, tc := range []struct {
		name      string
		ch        choice
		etagIsMD5 bool
		opens     bool
		named     feature
	}{
		{"nothing_proved", choice{}, true, false, featPutIntegrity},
		{"etag_proved_not_the_md5", etag, false, false, featPutIntegrity},
		{"etag_the_md5_under_kms", etag, true, false, featEncryption},
		{"crc32c_under_kms", choice{proved: true, sum: remote.ChecksumCRC32C}, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens, named := encryptionVerdict(tc.ch, kms, tc.etagIsMD5)
			if opens != tc.opens || (!opens && named != tc.named) {
				t.Errorf("encryptionVerdict = opens %v naming %s, want opens %v naming %s", opens, named, tc.opens, tc.named)
			}
		})
	}
}
