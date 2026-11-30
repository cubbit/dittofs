//go:build integration

package s3fault

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// These rows run on whatever target Service names: LocalStack in
// integration, and the production service the DITTOFS_TEST_S3_* variables
// name when they are set.

// With the endpoint unset, Service is LocalStack's endpoint and roots, and a
// bucket that exists there, whatever else the variables hold.
func TestServiceWithoutAnEndpointIsLocalStack(t *testing.T) {
	endpoint, _ := LocalStack(t)
	t.Setenv(envEndpoint, "")

	got := Service(t)
	if got.Endpoint != endpoint || got.Roots == nil || got.Production() {
		t.Fatalf("Service with %s unset: endpoint %q, roots %v, production %v; want LocalStack's %q, its roots, not production",
			envEndpoint, got.Endpoint, got.Roots != nil, got.Production(), endpoint)
	}
	if _, err := got.Admin.HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: &got.Bucket}); err != nil {
		t.Fatalf("HeadBucket %s on LocalStack: %v, want the target's bucket to exist", got.Bucket, err)
	}
}

// Emulator, and FreshBucket on it, reach LocalStack with a production
// service's variables set.
func TestEmulatorIgnoresTheVariables(t *testing.T) {
	endpoint, _ := LocalStack(t)
	for k, v := range map[string]string{
		envService: "elsewhere", envEndpoint: "https://s3.invalid", envRegion: "elsewhere-1",
		envKeyID: "AKIDFAKE", envSecret: "fake-secret", envBucket: "elsewhere",
	} {
		t.Setenv(k, v)
	}

	e := Emulator(t)
	if e.Endpoint != endpoint || e.Production() {
		t.Fatalf("Emulator with the variables set: endpoint %q, production %v; want LocalStack's %q, not production", e.Endpoint, e.Production(), endpoint)
	}
	b := FreshBucket(t, e)
	if _, err := e.Admin.HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: &b.Name}); err != nil {
		t.Fatalf("HeadBucket %s on LocalStack: %v, want FreshBucket to have created it there", b.Name, err)
	}
}

// Two fresh buckets are two buckets, and neither outlives its test, even
// with versions and a delete marker left in it.
func TestFreshBucketsAreDistinctAndRemoved(t *testing.T) {
	target := Service(t)
	var names []string
	t.Run("two", func(t *testing.T) {
		for range 2 {
			b := FreshBucket(t, target)
			names = append(names, b.Name)
			if !strings.HasPrefix(b.Name, testPrefix) {
				t.Fatalf("FreshBucket named %q, want the prefix %q the sweep reaches", b.Name, testPrefix)
			}
			versioned(t, target.Admin, b.Name)
			putVersions(t, target.Admin, b.Name, "k")
		}
	})
	if len(names) != 2 || names[0] == names[1] {
		t.Fatalf("two FreshBucket calls named %q, want two distinct buckets", names)
	}
	for _, name := range names {
		if exists(t, target.Admin, name) {
			t.Errorf("bucket %s on %s after its test: still there, want it removed", name, target.Service)
		}
	}
}

// The sweep deletes the leftover buckets and keys under its prefix that are
// older than its cutoff, and keeps every younger one, the bucket it sweeps
// keys in, and every key outside the prefix. The cutoff is the injected
// clock: before the leftovers were made they are another run's, still going;
// after, a killed run's.
func TestSweepDeletesOnlyOldLeftoversUnderItsPrefix(t *testing.T) {
	target := Service(t)
	admin := target.Admin
	// A prefix of this test's own, so the sweep reaches no other run's leftovers.
	prefix := testPrefix + "sw" + strings.ToLower(rand.Text()[:8]) + "-"
	own, leftover := prefix+"own", prefix+"leftover"
	for _, name := range []string{own, leftover} {
		createBucket(t, target, name)
	}
	versioned(t, admin, own)
	putVersions(t, admin, own, prefix+"ns/k")
	putVersions(t, admin, own, "other/k")
	putVersions(t, admin, leftover, "k")

	start := time.Now()
	if err := sweep(t.Context(), admin, own, prefix, start.Add(-time.Hour)); err != nil {
		t.Fatalf("sweep before the leftovers were made: %v", err)
	}
	if !exists(t, admin, leftover) || versions(t, admin, own, prefix) != 3 {
		t.Fatalf("after a sweep older than them: bucket %s kept %v, %d versions under %s, want it kept and 3",
			leftover, exists(t, admin, leftover), versions(t, admin, own, prefix), prefix)
	}

	if err := sweep(t.Context(), admin, own, prefix, start.Add(time.Hour)); err != nil {
		t.Fatalf("sweep after the leftovers were made: %v", err)
	}
	if exists(t, admin, leftover) {
		t.Errorf("after a sweep younger than it: bucket %s kept, want it deleted", leftover)
	}
	if !exists(t, admin, own) {
		t.Errorf("after the sweep: the bucket it swept keys in, %s, deleted, want it kept", own)
	}
	if n := versions(t, admin, own, prefix); n != 0 {
		t.Errorf("after the sweep: %d versions under %s in %s, want 0", n, prefix, own)
	}
	if n := versions(t, admin, own, "other/"); n != 3 {
		t.Errorf("after the sweep: %d versions under other/ in %s, want all 3 kept, being outside the prefix", n, own)
	}
}

func versioned(t *testing.T, admin *s3.Client, bucket string) {
	t.Helper()
	if _, err := admin.PutBucketVersioning(t.Context(), &s3.PutBucketVersioningInput{
		Bucket:                  &bucket,
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	}); err != nil {
		t.Fatalf("PutBucketVersioning %s: %v", bucket, err)
	}
}

// putVersions puts key twice and deletes it, which on a versioned bucket
// leaves two versions and a delete marker.
func putVersions(t *testing.T, admin *s3.Client, bucket, key string) {
	t.Helper()
	for range 2 {
		if _, err := admin.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &bucket, Key: &key, Body: strings.NewReader("x")}); err != nil {
			t.Fatalf("PutObject %s/%s: %v", bucket, key, err)
		}
	}
	if _, err := admin.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: &bucket, Key: &key}); err != nil {
		t.Fatalf("DeleteObject %s/%s: %v", bucket, key, err)
	}
}

// versions counts the versions and delete markers under prefix in bucket.
func versions(t *testing.T, admin *s3.Client, bucket, prefix string) int {
	t.Helper()
	out, err := admin.ListObjectVersions(context.Background(), &s3.ListObjectVersionsInput{Bucket: &bucket, Prefix: &prefix})
	if err != nil {
		t.Fatalf("ListObjectVersions %s/%s: %v", bucket, prefix, err)
	}
	return len(out.Versions) + len(out.DeleteMarkers)
}

func exists(t *testing.T, admin *s3.Client, bucket string) bool {
	t.Helper()
	_, err := admin.HeadBucket(context.Background(), &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	var missing *types.NotFound
	if errors.As(err, &missing) {
		return false
	}
	if err != nil {
		t.Fatalf("HeadBucket %s: %v", bucket, err)
	}
	return true
}
