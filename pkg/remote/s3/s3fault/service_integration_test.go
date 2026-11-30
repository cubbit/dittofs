//go:build integration

package s3fault

import (
	"crypto/rand"
	"errors"
	"os"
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

// With every variable unset, Service is LocalStack's endpoint and roots, and
// a bucket that exists there.
func TestServiceWithoutTheVariablesIsLocalStack(t *testing.T) {
	endpoint, _ := LocalStack(t)
	for _, k := range []string{envService, envEndpoint, envRegion, envKeyID, envSecret, envBucket} {
		t.Setenv(k, "")
	}

	got := Service(t)
	if got.Endpoint != endpoint || got.Roots == nil || got.Production() {
		t.Fatalf("Service with the variables unset: endpoint %q, roots %v, production %v; want LocalStack's %q, its roots, not production",
			got.Endpoint, got.Roots != nil, got.Production(), endpoint)
	}
	if !exists(t, got.Admin, got.Bucket) {
		t.Fatalf("bucket %s on LocalStack: missing, want the target's bucket to exist", got.Bucket)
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
	if !exists(t, e.Admin, b.Name) {
		t.Fatalf("bucket %s on LocalStack: missing, want FreshBucket to have created it there", b.Name)
	}
}

// Two fresh buckets are two buckets on the target the variables name, and
// neither outlives its test, even with versions and a delete marker left in
// it.
func TestFreshBucketsAreDistinctAndRemoved(t *testing.T) {
	target := Service(t)
	if want := os.Getenv(envEndpoint); want != "" && (target.Endpoint != want || !target.Production()) {
		t.Fatalf("Service with %s=%s: %s, production %v; want that endpoint, production", envEndpoint, want, target, target.Production())
	}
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
	if t.Failed() {
		return
	}
	if len(names) != 2 || names[0] == names[1] {
		t.Fatalf("two FreshBucket calls named %q, want two distinct buckets", names)
	}
	for _, name := range names {
		if !gone(t, target.Admin, name) {
			t.Errorf("bucket %s on %s after its test: still there, want it removed", name, target.Service)
		}
	}
}

// The sweep deletes the leftover buckets and keys under its prefix that are
// older than its cutoff, and keeps every younger one, the bucket it sweeps
// keys in, and every key outside the prefix. The cutoff stands for the
// clock: before the leftovers were made they are another run's, still
// going; after, a killed run's.
func TestSweepDeletesOnlyOldLeftoversUnderItsPrefix(t *testing.T) {
	target := Service(t)
	admin := target.Admin
	prefix := ownPrefix()
	own, leftover := prefix+"own", prefix+"leftover"
	for _, name := range []string{own, leftover} {
		createBucket(t, target, name)
		versioned(t, admin, name)
	}
	putVersions(t, admin, own, prefix+"ns/k")
	putVersions(t, admin, own, "other/k")
	putVersions(t, admin, leftover, "k")

	start := time.Now()
	if err := sweep(t.Context(), admin, target.Region, own, prefix, start.Add(-time.Hour)); err != nil {
		t.Fatalf("sweep before the leftovers were made: %v", err)
	}
	if !exists(t, admin, leftover) || versions(t, admin, own, prefix) != 3 {
		t.Fatalf("after a sweep older than them: bucket %s kept %v, %d versions under %s, want it kept and 3",
			leftover, exists(t, admin, leftover), versions(t, admin, own, prefix), prefix)
	}

	if err := sweep(t.Context(), admin, target.Region, own, prefix, start.Add(time.Hour)); err != nil {
		t.Fatalf("sweep after the leftovers were made: %v", err)
	}
	if !gone(t, admin, leftover) {
		t.Errorf("after a sweep younger than it: bucket %s, versioned and holding versions, kept, want it deleted", leftover)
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

// Service sweeps on its first call on a bucket in a test binary, and not
// again on the next: a leftover made between the two calls is kept.
func TestServiceSweepsOnceOnItsFirstCall(t *testing.T) {
	target := Service(t)
	prefix := ownPrefix()
	first, second := prefix+"first", prefix+"second"
	createBucket(t, target, first)

	// The cutoff an hour ahead stands for the clock past a killed run's age.
	got := serviceOn(t, os.Getenv, prefix, time.Now().Add(time.Hour))
	if !gone(t, got.Admin, first) {
		t.Fatalf("after the first Service call: bucket %s kept, want the sweep to have deleted it", first)
	}

	createBucket(t, target, second)
	got = serviceOn(t, os.Getenv, prefix, time.Now().Add(time.Hour))
	if !got.Production() {
		// LocalStack's target is a fresh bucket each call, which the sweep
		// keys on, so a second call sweeps again there.
		return
	}
	if !exists(t, got.Admin, second) {
		t.Fatalf("after the second Service call: bucket %s deleted, want the sweep run only once per bucket", second)
	}
}

// ownPrefix is a prefix under testPrefix of this test's own, so the sweeps a
// test runs reach no other run's leftovers.
func ownPrefix() string {
	return testPrefix + "sw" + strings.ToLower(rand.Text()[:8]) + "-"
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

// versions counts the versions and delete markers under prefix in bucket;
// the tests leave fewer than a page.
func versions(t *testing.T, admin *s3.Client, bucket, prefix string) int {
	t.Helper()
	out, err := admin.ListObjectVersions(t.Context(), &s3.ListObjectVersionsInput{Bucket: &bucket, Prefix: &prefix})
	if err != nil {
		t.Fatalf("ListObjectVersions %s/%s: %v", bucket, prefix, err)
	}
	return len(out.Versions) + len(out.DeleteMarkers)
}

func exists(t *testing.T, admin *s3.Client, bucket string) bool {
	t.Helper()
	_, err := admin.HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	var missing *types.NotFound
	if errors.As(err, &missing) {
		return false
	}
	if err != nil {
		t.Fatalf("HeadBucket %s: %v", bucket, err)
	}
	return true
}

// gone polls until bucket is missing, for a minute at most, since a
// production service may answer for a deleted bucket a while longer.
func gone(t *testing.T, admin *s3.Client, bucket string) bool {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		if !exists(t, admin, bucket) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}
