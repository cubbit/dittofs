package s3

import (
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/cubbit/dittofs/pkg/remote"
)

// policyStatement is one statement of a bucket policy, as the service reads it.
type policyStatement struct {
	Effect    string
	Principal string
	Action    string
	Resource  string
}

// revokePolicy is a bucket policy denying every principal action on the keys
// of bucket under prefix, and nothing else. It names object keys only, so the
// credential that sets it still deletes it, and the bucket, and reaches every
// other prefix.
func revokePolicy(bucket, prefix, action string) []byte {
	b, err := json.Marshal(struct {
		Version   string
		Statement []policyStatement
	}{"2012-10-17", []policyStatement{{"Deny", "*", action, "arn:aws:s3:::" + bucket + "/" + prefix + "*"}}})
	if err != nil {
		panic(err) // a struct of strings always marshals
	}

	return b
}

// encryptionVerdict is what Open on a bucket under a default encryption must
// do, from what was measured on that bucket: sum, the mechanism the service's
// check chose; algs, the default's algorithms as the bucket reads them back;
// and etagIsMD5, whether a put under the default answered the content MD5 as
// its ETag. A checked checksum holds whatever the default. Under the ETag, an
// ETag that is not the MD5 fails step 1's proof, which names put_integrity;
// one that is opens only under no default or AES256, since a KMS key, or any
// algorithm not known to keep it, refuses naming encryption.
func encryptionVerdict(sum remote.Checksum, algs []types.ServerSideEncryption, etagIsMD5 bool) (opens bool, named feature) {
	switch {
	case sum != remote.ChecksumNone:
		return true, 0
	case !etagIsMD5:
		return false, featPutIntegrity
	}

	for _, a := range algs {
		if a != types.ServerSideEncryptionAes256 {
			return false, featEncryption
		}
	}

	return true, 0
}

func TestRevokePolicyDeniesOnlyThePrefix(t *testing.T) {
	var p struct {
		Version   string
		Statement []policyStatement
	}
	if err := json.Unmarshal(revokePolicy("b", "ns/", "s3:PutObject"), &p); err != nil {
		t.Fatalf("the policy does not parse: %v", err)
	}

	want := policyStatement{"Deny", "*", "s3:PutObject", "arn:aws:s3:::b/ns/*"}
	if p.Version != "2012-10-17" || len(p.Statement) != 1 || p.Statement[0] != want {
		t.Errorf("policy version %q, statements %+v; want 2012-10-17 and only %+v", p.Version, p.Statement, want)
	}
}

func TestEncryptionVerdictFollowsTheMeasurement(t *testing.T) {
	aes, kms := types.ServerSideEncryptionAes256, types.ServerSideEncryptionAwsKms
	for _, tc := range []struct {
		name      string
		sum       remote.Checksum
		algs      []types.ServerSideEncryption
		etagIsMD5 bool
		opens     bool
		named     feature
	}{
		{"crc32c_under_kms_broken_etag", remote.ChecksumCRC32C, []types.ServerSideEncryption{kms}, false, true, 0},
		{"etag_no_default", remote.ChecksumNone, nil, true, true, 0},
		{"etag_under_aes256", remote.ChecksumNone, []types.ServerSideEncryption{aes}, true, true, 0},
		{"etag_under_kms_kept", remote.ChecksumNone, []types.ServerSideEncryption{kms}, true, false, featEncryption},
		{"etag_under_kms_broken", remote.ChecksumNone, []types.ServerSideEncryption{kms}, false, false, featPutIntegrity},
		{"etag_under_aes256_broken", remote.ChecksumNone, []types.ServerSideEncryption{aes}, false, false, featPutIntegrity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens, named := encryptionVerdict(tc.sum, tc.algs, tc.etagIsMD5)
			if opens != tc.opens || (!opens && named != tc.named) {
				t.Errorf("encryptionVerdict = opens %v naming %s, want opens %v naming %s", opens, named, tc.opens, tc.named)
			}
		})
	}
}
