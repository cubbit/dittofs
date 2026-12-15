//go:build integration && remote_service

package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/cubbit/dittofs/pkg/remote"
)

// These rows apply a bucket setting LocalStack cannot hold to a fresh bucket
// of a production service, then judge Open or Health on it. Each verdict is
// compared with the property measured on the same bucket, never with a fixed
// answer, so a judgement right on LocalStack and wrong on the service fails;
// each row logs the verdict it reached. A setting the service refuses skips
// its row (applied), and so does one it accepts and does not hold, read back
// or measured: the row cannot reach its verdict on a bucket without it.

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
// refused naming storage_class when it reported another. No row configures a
// class whose gets need a restore: NewClient refuses one before any request.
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

// reportedClass is the class a get of key reports.
func (r *openRig) reportedClass(t *testing.T, key string) string {
	t.Helper()

	out, err := r.tg.Admin.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &r.tg.Bucket, Key: &key})
	if err != nil {
		t.Fatalf("GetObject %s: %v", key, err)
	}
	_ = out.Body.Close()

	return classRead(out.StorageClass)
}

// archiveAccessMinDays is the fewest days S3 accepts for the ARCHIVE_ACCESS tier.
const archiveAccessMinDays = 90

// An intelligent-tiering configuration with an archive tier over the store's
// prefix, read back as held: Open is refused naming tiering.
func TestOpenUnderAnArchiveTierOnThePrefix(t *testing.T) {
	realBucket(t)

	r := newOpenRig(t, freshService, nil)

	const id = "archive"
	_, err := r.tg.Admin.PutBucketIntelligentTieringConfiguration(t.Context(), &s3.PutBucketIntelligentTieringConfigurationInput{
		Bucket: &r.tg.Bucket, Id: aws.String(id),
		IntelligentTieringConfiguration: &types.IntelligentTieringConfiguration{
			Id: aws.String(id), Status: types.IntelligentTieringStatusEnabled,
			Filter:   &types.IntelligentTieringFilter{Prefix: aws.String(r.ns)},
			Tierings: []types.Tiering{{AccessTier: types.IntelligentTieringAccessTierArchiveAccess, Days: aws.Int32(archiveAccessMinDays)}},
		},
	})
	r.applied(t, "an archive tiering configuration on the prefix", err)

	out, err := r.tg.Admin.ListBucketIntelligentTieringConfigurations(t.Context(), &s3.ListBucketIntelligentTieringConfigurationsInput{Bucket: &r.tg.Bucket})
	if _, code := reply(err); err != nil && !unsupported(err) && code != "NoSuchConfiguration" {
		t.Fatalf("reading the tiering configurations back: %v", err)
	}

	if err != nil || !slices.ContainsFunc(out.IntelligentTieringConfigurationList, func(c types.IntelligentTieringConfiguration) bool {
		return aws.ToString(c.Id) == id && c.Status == types.IntelligentTieringStatusEnabled && len(c.Tierings) > 0
	}) {
		t.Skipf("%s accepted an archive tiering configuration and does not read it back: the bucket does not hold it", r.tg.Service)
	}

	s, _, err := r.open(t)
	t.Logf("%s holds the archive tiering configuration: the open must refuse naming tiering", r.tg.Service)
	r.refused(t, s, err, []feature{featTiering})
}

// A default encryption of each kind, applied for real: step 1 is run on the
// bucket under it and the ETag of a put is compared with the content MD5,
// and Open follows what was measured, as encryptionVerdict says, making the
// choice step 1 made there.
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
			// decision: Scaleway answers an aws:kms default 400 InvalidArgument
			// unless it names a key of its own key manager, which the run
			// holds none of and may not make: the row records it refused, as
			// a 501 is. Withdraw it once a run holds a KMS key per service.
			if _, code := reply(err); r.tg.Service == serviceScaleway && alg == types.ServerSideEncryptionAwsKms && code == "InvalidArgument" {
				t.Skipf("%s does not take a default encryption aws:kms without a key of its own: %v", r.tg.Service, err)
			}
			r.applied(t, "a default encryption "+string(alg), err)

			def := r.defaultEncryption(t)
			if def == nil || !slices.ContainsFunc(def.Rules, func(r types.ServerSideEncryptionRule) bool {
				d := r.ApplyServerSideEncryptionByDefault
				return d != nil && d.SSEAlgorithm == alg
			}) {
				t.Skipf("%s accepted a default encryption %s and does not read it back: the bucket does not hold it", r.tg.Service, alg)
			}

			// At the size step 1 proves at, since a service may change its ETag with size.
			body := randomBytes(openBlock)
			key := r.ns + "etag-probe"
			put, err := r.tg.Admin.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &r.tg.Bucket, Key: &key, Body: bytes.NewReader(body)})
			if err != nil {
				t.Fatalf("PutObject %s under the default: %v", key, err)
			}

			sum := md5.Sum(body)
			isMD5 := etagIsMD5(put.ETag, sum[:])

			ch, _, err := proveIntegrity(t.Context(), r.c, r.ns+"measure/", max(openBlock, int64(remote.MaxControl)))
			if err != nil {
				t.Fatalf("step 1 on the bucket under %s: %v", alg, err)
			}

			opens, named := encryptionVerdict(ch, def, isMD5)
			t.Logf("%s under %s: the ETag is the content MD5 %v, step 1 proved %v with %v: the open must open %v",
				r.tg.Service, alg, isMD5, ch.proved, ch.sum, opens)

			s, _, err := r.open(t)
			switch {
			case opens:
				if err != nil {
					t.Fatalf("Open: %v, want it to open", err)
				}

				if got := s.(*store).choice; got.proved != ch.proved || got.sum != ch.sum {
					t.Errorf("Open chose %v (proved %v), want %v (proved %v), step 1's on the same bucket", got.sum, got.proved, ch.sum, ch.proved)
				}
			case named == featPutIntegrity:
				r.refused(t, s, err, []feature{featPutIntegrity}, append(slices.Clone(probeFeatures), featEncryption)...)
			default:
				r.refused(t, s, err, []feature{named})
			}
		})
	}
}

// defaultEncryption is the bucket's default encryption as the service reads
// it back, nil when it holds none.
func (r *openRig) defaultEncryption(t *testing.T) *types.ServerSideEncryptionConfiguration {
	t.Helper()

	out, err := r.tg.Admin.GetBucketEncryption(t.Context(), &s3.GetBucketEncryptionInput{Bucket: &r.tg.Bucket})
	if _, code := reply(err); unsupported(err) || code == "ServerSideEncryptionConfigurationNotFoundError" {
		return nil
	}
	if err != nil {
		t.Fatalf("reading the default encryption back: %v", err)
	}

	return out.ServerSideEncryptionConfiguration
}

// Bounds for a bucket policy to take effect: the service applies a policy
// some time after it accepts it, and may serve one request under it and the
// next without, so a row polls the access the policy changes, the condition
// itself, until policySettled answers in a row agree or policyBound passes.
const (
	policyBound   = 2 * time.Minute
	policyPoll    = time.Second
	policySettled = 3
)

// Access to one store's own prefix revoked by a bucket policy, per direction:
// that direction's probe fails ErrDenied on that store while it passes on a
// store of a neighbouring prefix of the same bucket; with the policy deleted,
// it passes again. The policy is first put on the bucket while it is empty,
// to see that it leaves the neighbouring prefix reachable.
func TestHealthUnderAPrefixRevoke(t *testing.T) {
	realBucket(t)

	for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
		t.Run(probeOp[d], func(t *testing.T) {
			r := newOpenRig(t, freshService, nil)
			neighbour := r.tg.Namespace(t)
			ownKey, otherKey := r.healthKey(), neighbour+"control/health"
			action := "s3:" + probeOp[d]

			held, set := false, false
			revoke := func() {
				t.Helper()
				_, err := r.tg.Admin.PutBucketPolicy(t.Context(), &s3.PutBucketPolicyInput{
					Bucket: &r.tg.Bucket, Policy: aws.String(revokePolicy(arnResource(r.tg.Bucket, r.ns), action)),
				})
				// Scaleway refuses the ARN as malformed and takes the bare
				// bucket/prefix form instead.
				if _, code := reply(err); r.tg.Service == serviceScaleway && code == "MalformedPolicy" {
					_, err = r.tg.Admin.PutBucketPolicy(t.Context(), &s3.PutBucketPolicyInput{
						Bucket: &r.tg.Bucket, Policy: aws.String(revokePolicy(r.tg.Bucket+"/"+r.ns+"*", action)),
					})
				}
				r.applied(t, "a bucket policy denying "+action+" on one prefix", err)
				set = true

				if !r.untilAccess(t, ownKey, d, true) {
					if held {
						t.Fatalf("%s held a policy denying %s on one prefix once, and not again within %v", r.tg.Service, action, policyBound)
					}
					t.Skipf("%s accepted a policy denying %s on one prefix and still serves it after %v: the bucket does not hold it", r.tg.Service, action, policyBound)
				}
				held = true
			}

			restore := func() {
				t.Helper()
				if _, err := r.tg.Admin.DeleteBucketPolicy(t.Context(), &s3.DeleteBucketPolicyInput{Bucket: &r.tg.Bucket}); err != nil {
					t.Fatalf("deleting the policy: %v", err)
				}

				if !r.untilAccess(t, ownKey, d, false) {
					t.Fatalf("%s still denies %s on the revoked prefix %v after its policy was deleted", r.tg.Service, action, policyBound)
				}
			}

			t.Cleanup(func() {
				// A policy the service refused was never set, and a service
				// with no policies, as Cubbit DS3, refuses the delete too.
				if !set {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
				defer cancel()
				_, err := r.tg.Admin.DeleteBucketPolicy(ctx, &s3.DeleteBucketPolicyInput{Bucket: &r.tg.Bucket})
				if _, code := reply(err); err != nil && code != "NoSuchBucketPolicy" {
					t.Errorf("deleting the policy of bucket %s: %v", r.tg.Bucket, err)
				}
			})

			revoke()
			if !r.untilAccess(t, otherKey, d, false) {
				t.Skipf("%s denies the neighbouring prefix under a policy denying %s on one prefix only: it denies what a policy does not allow", r.tg.Service, action)
			}
			restore()

			own := openForHealth(t, r)
			// The seeded source is spent; the neighbour's check draws under its own prefix.
			r.c.setCheckSources(nil, bytes.NewReader(checkSeed))

			other, _, err := Open(t.Context(), r.c, neighbour, remote.Mutable)
			if err != nil {
				t.Fatalf("Open of the neighbouring prefix: %v", err)
			}
			t.Cleanup(func() { _ = other.Close() })

			revoke()
			t.Logf("%s holds a policy denying %s on one prefix: its probe must fail ErrDenied, the neighbour's pass", r.tg.Service, action)
			probeAs(t, own, d, true, "the revoked prefix")
			probeAs(t, other, d, false, "the neighbouring prefix")

			restore()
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

// untilAccess polls the credential's access of direction d to key until
// policySettled answers in a row are denial want, or policyBound passes, and
// reports whether they were.
func (r *openRig) untilAccess(t *testing.T, key string, d remote.Direction, want bool) bool {
	t.Helper()

	deadline := time.Now().Add(policyBound)
	for agreed := 0; ; {
		if denied, answered := r.denied(t, key, d); answered && denied == want {
			agreed++
		} else {
			agreed = 0
		}

		if agreed == policySettled {
			return true
		}

		if time.Now().After(deadline) {
			return false
		}

		select {
		case <-t.Context().Done():
			return false
		case <-time.After(policyPoll):
		}
	}
}

// denied reports whether the service denies the credential a request of
// direction d to key, the request that direction's probe sends: a put of the
// health body, or a get, where a key not there, 404 NoSuchKey, is access
// allowed. A 5xx is no answer; any answer but these and 403 AccessDenied
// fails t.
func (r *openRig) denied(t *testing.T, key string, d remote.Direction) (denied, answered bool) {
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

	status, code := reply(err)
	switch {
	case err == nil, status == http.StatusNotFound && code == "NoSuchKey":
		return false, true
	case status == http.StatusForbidden && code == "AccessDenied":
		return true, true
	case status >= http.StatusInternalServerError:
		return false, false
	}

	t.Fatalf("%s of %s: %v, want success, 404 NoSuchKey, 403 AccessDenied or a 5xx", probeOp[d], key, err)

	return false, false
}
