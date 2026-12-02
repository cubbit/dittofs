//go:build integration && remote_service

package s3

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/cubbit/dittofs/pkg/remote"
)

// These rows apply a bucket setting LocalStack cannot hold to a fresh bucket
// of a production service, then judge Open or Health on it. Each verdict is
// compared with the property measured on the same bucket, never with a fixed
// answer, so a judgement right on LocalStack and wrong on the service fails.
//
// decision: a setting the service refuses skips its row, naming the service
// and the setting (applied); a setting it accepts is read back or measured,
// and the row logs which verdict it reached, the refusal or an open because
// the property was measured absent, so a service that accepts a setting and
// ignores it is seen in the run's output rather than reported as held. The
// logs are what Appendix B records per service. A row that no measured
// service holds is named in the deferral ledger's row on such rows, not left
// skipping unseen. Fail instead of skipping once a service is supported that
// must hold the setting.

// realBucket fails t at once when the DITTOFS_TEST_S3_* variables name no
// production service: LocalStack cannot hold the setting the row needs.
func realBucket(t *testing.T) {
	t.Helper()

	if !productionRun() {
		t.Fatal("this row needs a production service, named by the DITTOFS_TEST_S3_* variables: LocalStack cannot hold its setting")
	}
}

// Each storage class the service accepts on a put is the class a get then
// reports, or not: Open on a store configured for it opens, every object it
// wrote reported in that class, when the get reported the class put, and is
// refused naming storage_class when it reported another.
func TestOpenInTheClassTheServiceReports(t *testing.T) {
	realBucket(t)

	for _, class := range []string{"STANDARD", "STANDARD_IA"} {
		t.Run(class, func(t *testing.T) {
			r := newOpenRig(t, freshService, func(c *ClientConfig) { c.StorageClass = class })

			key := r.ns + "class-probe"
			_, err := r.tg.Admin.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: &r.tg.Bucket, Key: &key, Body: bytes.NewReader(healthBody), StorageClass: types.StorageClass(class),
			})
			r.applied(t, "a put in "+class, err)

			reported := r.reportedClass(t, key)
			t.Logf("%s reports a put in %s as %s", r.tg.Service, class, reported)

			s, _, err := r.open(t)
			if reported != class {
				t.Logf("%s ignores the class %s: the open must refuse naming storage_class", r.tg.Service, class)
				r.refused(t, s, err, []feature{featStorageClass})

				return
			}

			if err != nil {
				t.Fatalf("Open in %s, which the service reports as put: %v, want it to open", class, err)
			}

			if got := r.reportedClass(t, r.healthKey()); got != class {
				t.Errorf("the health object the open wrote is reported in %s, want %s, the store's class", got, class)
			}
		})
	}
}

// reportedClass is the class a get of key reports; S3 sends no class for
// STANDARD.
func (r *openRig) reportedClass(t *testing.T, key string) string {
	t.Helper()

	out, err := r.tg.Admin.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &r.tg.Bucket, Key: &key})
	if err != nil {
		t.Fatalf("GetObject %s: %v", key, err)
	}
	_ = out.Body.Close()

	if out.StorageClass == "" {
		return string(types.StorageClassStandard)
	}

	return string(out.StorageClass)
}

// An intelligent-tiering configuration with an archive tier over the store's
// prefix: Open is refused naming tiering when the bucket reads the
// configuration back, and opens when it does not.
func TestOpenUnderAnArchiveTierOnThePrefix(t *testing.T) {
	realBucket(t)

	r := newOpenRig(t, freshService, nil)

	const id = "archive"
	_, err := r.tg.Admin.PutBucketIntelligentTieringConfiguration(t.Context(), &s3.PutBucketIntelligentTieringConfigurationInput{
		Bucket: &r.tg.Bucket, Id: aws.String(id),
		IntelligentTieringConfiguration: &types.IntelligentTieringConfiguration{
			Id: aws.String(id), Status: types.IntelligentTieringStatusEnabled,
			Filter:   &types.IntelligentTieringFilter{Prefix: aws.String(r.ns)},
			Tierings: []types.Tiering{{AccessTier: types.IntelligentTieringAccessTierArchiveAccess, Days: aws.Int32(90)}},
		},
	})
	r.applied(t, "an archive tiering configuration on the prefix", err)

	out, err := r.tg.Admin.ListBucketIntelligentTieringConfigurations(t.Context(), &s3.ListBucketIntelligentTieringConfigurationsInput{Bucket: &r.tg.Bucket})

	var held bool
	switch {
	case err == nil:
		held = slices.ContainsFunc(out.IntelligentTieringConfigurationList, func(c types.IntelligentTieringConfiguration) bool {
			return aws.ToString(c.Id) == id && c.Status == types.IntelligentTieringStatusEnabled && len(c.Tierings) > 0
		})
	case !unsupported(err) && !apiCode(err, "NoSuchConfiguration"):
		t.Fatalf("reading the tiering configurations back: %v", err)
	}

	s, _, err := r.open(t)
	if !held {
		t.Logf("%s accepted the tiering configuration and does not read it back: the open must succeed", r.tg.Service)

		if err != nil {
			t.Fatalf("Open with the tiering configuration not held: %v, want it to open", err)
		}

		return
	}

	t.Logf("%s holds the archive tiering configuration: the open must refuse naming tiering", r.tg.Service)
	r.refused(t, s, err, []feature{featTiering})
}

// A default encryption of each kind, applied for real: the ETag of a put
// under it is compared with the content MD5, and Open follows what was
// measured, as encryptionVerdict says.
func TestOpenUnderEachDefaultEncryption(t *testing.T) {
	realBucket(t)

	for _, alg := range []types.ServerSideEncryption{types.ServerSideEncryptionAes256, types.ServerSideEncryptionAwsKms} {
		t.Run(string(alg), func(t *testing.T) {
			r := newOpenRig(t, freshService, nil)

			_, err := r.tg.Admin.PutBucketEncryption(t.Context(), &s3.PutBucketEncryptionInput{
				Bucket: &r.tg.Bucket,
				ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{Rules: []types.ServerSideEncryptionRule{{
					ApplyServerSideEncryptionByDefault: &types.ServerSideEncryptionByDefault{SSEAlgorithm: alg},
				}}},
			})
			r.applied(t, "a default encryption "+string(alg), err)

			algs := r.defaultEncryption(t)

			key := r.ns + "etag-probe"
			put, err := r.tg.Admin.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &r.tg.Bucket, Key: &key, Body: bytes.NewReader(healthBody)})
			if err != nil {
				t.Fatalf("PutObject %s under the default: %v", key, err)
			}

			sum := md5.Sum(healthBody)
			etagIsMD5 := aws.ToString(put.ETag) == `"`+hex.EncodeToString(sum[:])+`"`

			mech := r.probe(t).choice.sum
			opens, named := encryptionVerdict(mech, algs, etagIsMD5)
			t.Logf("%s under %s: reads back %q, ETag is the content MD5 %v, check chose %v: the open must open %v",
				r.tg.Service, alg, algs, etagIsMD5, mech, opens)

			s, _, err := r.open(t)
			switch {
			case opens:
				if err != nil {
					t.Fatalf("Open: %v, want it to open", err)
				}
			case named == featPutIntegrity:
				// Step 1 proved nothing, so no later step but the settings ran.
				r.refused(t, s, err, []feature{featPutIntegrity},
					featReadAfterWrite, featStorageClass, featRangeGet, featListBucket, featBatchDelete, featList, featConditionalPut, featEncryption)
			default:
				r.refused(t, s, err, []feature{named})
			}
		})
	}
}

// defaultEncryption is the bucket's default encryption algorithms as the
// service reads them back, none when it holds no default.
func (r *openRig) defaultEncryption(t *testing.T) []types.ServerSideEncryption {
	t.Helper()

	out, err := r.tg.Admin.GetBucketEncryption(t.Context(), &s3.GetBucketEncryptionInput{Bucket: &r.tg.Bucket})
	if unsupported(err) || apiCode(err, "ServerSideEncryptionConfigurationNotFoundError") {
		return nil
	}
	if err != nil {
		t.Fatalf("reading the default encryption back: %v", err)
	}

	var algs []types.ServerSideEncryption
	if c := out.ServerSideEncryptionConfiguration; c != nil {
		for _, rule := range c.Rules {
			if d := rule.ApplyServerSideEncryptionByDefault; d != nil {
				algs = append(algs, d.SSEAlgorithm)
			}
		}
	}

	return algs
}

// apiCode reports whether err is the service's answer of code.
func apiCode(err error, code string) bool {
	apiErr, ok := errors.AsType[smithy.APIError](err)
	return ok && apiErr.ErrorCode() == code
}

// The probe op a policy revokes for each direction.
var revokedAction = map[remote.Direction]string{remote.DirPut: "s3:PutObject", remote.DirGet: "s3:GetObject"}

// Bounds for a bucket policy to take effect: the service applies a policy
// some time after it accepts it, so a row polls the access the policy
// changes, the condition itself, until it changes or the bound passes.
const (
	policyBound = 2 * time.Minute
	policyPoll  = time.Second
)

// Access to one store's own prefix revoked by a bucket policy, per direction:
// that direction's probe fails ErrDenied on that store while it passes on a
// store of a neighbouring prefix of the same bucket, each as a request of the
// credential to the same key is measured; with the policy deleted, it passes
// again.
func TestHealthUnderAPrefixRevoke(t *testing.T) {
	realBucket(t)

	for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
		t.Run(probeOp[d], func(t *testing.T) {
			r := newOpenRig(t, freshService, nil)
			own := openForHealth(t, r)

			neighbour := r.tg.Namespace(t)
			// The seeded source is spent; the neighbour's check draws under its own prefix.
			r.c.setCheckSources(nil, bytes.NewReader(checkSeed))

			other, _, err := Open(t.Context(), r.c, neighbour, remote.Mutable)
			if err != nil {
				t.Fatalf("Open of the neighbouring prefix: %v", err)
			}
			t.Cleanup(func() { _ = other.Close() })

			deletePolicy := func() error {
				_, err := r.tg.Admin.DeleteBucketPolicy(t.Context(), &s3.DeleteBucketPolicyInput{Bucket: &r.tg.Bucket})
				return err
			}

			_, err = r.tg.Admin.PutBucketPolicy(t.Context(), &s3.PutBucketPolicyInput{
				Bucket: &r.tg.Bucket, Policy: aws.String(string(revokePolicy(r.tg.Bucket, r.ns, revokedAction[d]))),
			})
			r.applied(t, "a bucket policy denying "+revokedAction[d]+" on one prefix", err)
			t.Cleanup(func() { _ = deletePolicy() }) // runs before the namespaces' cleanups

			ownKey, otherKey := r.healthKey(), neighbour+"control/health"

			revoked := r.untilAccess(t, ownKey, d, true)
			if r.denied(t, otherKey, d) {
				if err := deletePolicy(); err != nil {
					t.Errorf("deleting the policy: %v", err)
				}
				t.Skipf("%s denies the neighbouring prefix under a policy denying only one prefix: it denies what a policy does not allow, and the row cannot revoke one prefix alone", r.tg.Service)
			}

			if !revoked {
				t.Logf("%s accepted the policy and still serves %s on the revoked prefix after %v: the probe must pass", r.tg.Service, revokedAction[d], policyBound)
			}

			probeAs(t, own, d, revoked, "the revoked prefix")
			probeAs(t, other, d, false, "the neighbouring prefix")

			if err := deletePolicy(); err != nil {
				t.Fatalf("deleting the policy: %v", err)
			}

			if !r.untilAccess(t, ownKey, d, false) {
				t.Fatalf("%s still denies %s on the revoked prefix %v after its policy was deleted", r.tg.Service, revokedAction[d], policyBound)
			}

			probeAs(t, own, d, false, "the restored prefix")
		})
	}
}

// probeAs checks a probe of d on s fails ErrDenied when denied, and passes
// otherwise.
func probeAs(t *testing.T, s remote.Store, d remote.Direction, denied bool, which string) {
	t.Helper()

	err := s.Health(t.Context(), d)
	if denied && !errors.Is(err, remote.ErrDenied) || !denied && err != nil {
		t.Errorf("Health(%s) on %s: %v, want denied %v as measured", probeOp[d], which, err, denied)
	}
}

// untilAccess polls the credential's access of direction d to key until its
// denial is want or policyBound passes, and reports whether it reached want.
func (r *openRig) untilAccess(t *testing.T, key string, d remote.Direction, want bool) bool {
	t.Helper()

	deadline := time.Now().Add(policyBound)
	for r.denied(t, key, d) != want {
		if time.Now().After(deadline) {
			return false
		}

		select {
		case <-t.Context().Done():
			return false
		case <-time.After(policyPoll):
		}
	}

	return true
}

// denied reports whether the service denies the credential a request of
// direction d to key, the request that direction's probe sends: a put of the
// health body, or a get. Any answer but success and 403 AccessDenied fails t.
func (r *openRig) denied(t *testing.T, key string, d remote.Direction) bool {
	t.Helper()

	var err error
	if d == remote.DirPut {
		_, err = r.tg.Admin.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &r.tg.Bucket, Key: &key, Body: bytes.NewReader(healthBody)})
	} else {
		var out *s3.GetObjectOutput
		if out, err = r.tg.Admin.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &r.tg.Bucket, Key: &key}); err == nil {
			_ = out.Body.Close()
		}
	}

	if err == nil {
		return false
	}

	if status, code := reply(err); status == http.StatusForbidden && code == "AccessDenied" {
		return true
	}

	t.Fatalf("%s of %s: %v, want success or 403 AccessDenied", probeOp[d], key, err)

	return false
}
