package s3fault

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Target is the S3 service a row runs against: a production service named by the
// DITTOFS_TEST_S3_* variables, or LocalStack when DITTOFS_TEST_S3_ENDPOINT is unset.
type Target struct {
	Service, Endpoint, Region    string
	AccessKeyID, SecretAccessKey string
	Roots                        *x509.CertPool // nil: the system's roots
	Bucket                       string         // disposable namespaces are fresh prefixes of it
	Admin                        *s3.Client     // reaches the service without the fault transport
}

// The variables naming a production service; with the endpoint unset the
// target is LocalStack.
const (
	envService  = "DITTOFS_TEST_S3_SERVICE"
	envEndpoint = "DITTOFS_TEST_S3_ENDPOINT"
	envRegion   = "DITTOFS_TEST_S3_REGION"
	envKeyID    = "DITTOFS_TEST_S3_ACCESS_KEY_ID"
	envSecret   = "DITTOFS_TEST_S3_SECRET_ACCESS_KEY"
	envBucket   = "DITTOFS_TEST_S3_BUCKET"
)

// testPrefix starts every bucket FreshBucket makes and every key the sweep
// may delete in a production target's bucket, so the sweep reaches nothing
// a run did not leave.
const testPrefix = "dittofs-test-"

// sweepAge is how old a leftover must be before the sweep deletes it: no run
// lasts longer, so anything older belongs to a run that was killed. It must
// stay at least the timeout of the cell that runs the production row.
const sweepAge = 3 * time.Hour

// Service is the target the DITTOFS_TEST_S3_* variables name, or LocalStack's
// with DITTOFS_TEST_S3_ENDPOINT unset. A production target's bucket is the
// runner's; LocalStack's is a fresh bucket of the test's. The first call in a
// test binary sweeps what killed runs left on the target.
func Service(tb testing.TB) Target {
	tb.Helper()
	t, ok, err := readVars(os.Getenv)
	if err != nil {
		tb.Fatal(err)
	}
	if !ok {
		t = Emulator(tb)
	} else {
		t.Admin = adminClient(tb, t)
	}
	sweeps.Lock()
	err, done := sweeps.done[t.Endpoint]
	if !done {
		err = sweep(tb.Context(), t.Admin, t.Bucket, testPrefix, time.Now().Add(-sweepAge))
		sweeps.done[t.Endpoint] = err
	}
	sweeps.Unlock()
	if err != nil {
		tb.Fatalf("sweeping %s's leftovers: %v", t.Service, err)
	}
	return t
}

// sweeps runs the sweep once per test binary and endpoint, so a test that
// unsets the variables and reaches LocalStack first does not stand in for the
// production service's sweep. A failed sweep fails every later Service call
// on its endpoint, since leftovers on a production service are billed.
var sweeps = struct {
	sync.Mutex
	done map[string]error
}{done: map[string]error{}}

// Emulator is LocalStack's target whatever the variables say, with a fresh
// bucket of the test's as its bucket. It skips or fails as LocalStack does
// when LocalStack's endpoint is unset.
func Emulator(tb testing.TB) Target {
	tb.Helper()
	endpoint, roots := LocalStack(tb)
	t := Target{
		Service: "localstack", Endpoint: endpoint, Region: "us-east-1",
		AccessKeyID: "test", SecretAccessKey: "test", Roots: roots,
	}
	t.Admin = adminClient(tb, t)
	t.Bucket = FreshBucket(tb, t).Name
	return t
}

// Production reports whether the target is a production service, not
// LocalStack.
func (t Target) Production() bool { return t.Service != "localstack" }

// readVars reads the production target's variables through lookup, where an
// empty value is an unset one. ok is false with the endpoint unset; with it
// set, every other variable is required, since a half-set run is a mistake,
// not an absent service.
func readVars(lookup func(string) string) (t Target, ok bool, err error) {
	t = Target{
		Service: lookup(envService), Endpoint: lookup(envEndpoint), Region: lookup(envRegion),
		AccessKeyID: lookup(envKeyID), SecretAccessKey: lookup(envSecret), Bucket: lookup(envBucket),
	}
	if t.Endpoint == "" {
		return Target{}, false, nil
	}
	for _, v := range []struct{ name, value string }{
		{envService, t.Service}, {envRegion, t.Region}, {envKeyID, t.AccessKeyID},
		{envSecret, t.SecretAccessKey}, {envBucket, t.Bucket},
	} {
		if v.value == "" {
			return Target{}, false, fmt.Errorf("%s is set but %s is not: a production run needs all of %s, %s, %s, %s, %s and %s",
				envEndpoint, v.name, envService, envEndpoint, envRegion, envKeyID, envSecret, envBucket)
		}
	}
	if t.Service == "localstack" {
		return Target{}, false, fmt.Errorf("%s is localstack, the name of the emulator's target: name the production service", envService)
	}
	return t, true, nil
}

// adminClient is an SDK client on the target, with the target's credentials
// and roots, outside any fault transport; its idle connections close at the
// test's end.
func adminClient(tb testing.TB, t Target) *s3.Client {
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: t.Roots}}
	tb.Cleanup(tr.CloseIdleConnections) // runs after the cleanups registered later
	return s3.New(s3.Options{
		Region:       t.Region,
		BaseEndpoint: aws.String(t.Endpoint),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(t.AccessKeyID, t.SecretAccessKey, ""),
		Retryer:      aws.NopRetryer{},
		// The checksums a test sends are its own, as the store's are.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		HTTPClient:                 &http.Client{Timeout: 30 * time.Second, Transport: tr},
	})
}

// sweep deletes what a killed run left behind, older than before: every
// bucket named with prefix but bucket itself, and every version and delete
// marker under prefix in bucket. A run's own leftovers are younger than
// before, so a run still going keeps them.
func sweep(ctx context.Context, admin *s3.Client, bucket, prefix string, before time.Time) error {
	pages := s3.NewListBucketsPaginator(admin, &s3.ListBucketsInput{Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("listing buckets: %w", err)
		}
		for _, b := range page.Buckets {
			name := aws.ToString(b.Name)
			// The prefix filter is applied here too: a service may ignore it.
			if name == bucket || !strings.HasPrefix(name, prefix) || !aws.ToTime(b.CreationDate).Before(before) {
				continue
			}
			if err := deleteVersions(ctx, admin, name, "", time.Time{}); err != nil {
				return fmt.Errorf("emptying bucket %s: %w", name, err)
			}
			if _, err := admin.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &name}); err != nil {
				return fmt.Errorf("deleting bucket %s: %w", name, err)
			}
		}
	}
	if err := deleteVersions(ctx, admin, bucket, prefix, before); err != nil {
		return fmt.Errorf("deleting keys under %s in %s: %w", prefix, bucket, err)
	}
	return nil
}

// deleteVersions deletes every version and delete marker under prefix in
// bucket last modified before before, or all of them when before is zero.
func deleteVersions(ctx context.Context, admin *s3.Client, bucket, prefix string, before time.Time) error {
	pages := s3.NewListObjectVersionsPaginator(admin, &s3.ListObjectVersionsInput{Bucket: &bucket, Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		var ids []types.ObjectIdentifier
		old := func(key, version *string, modified *time.Time) {
			if before.IsZero() || aws.ToTime(modified).Before(before) {
				ids = append(ids, types.ObjectIdentifier{Key: key, VersionId: version})
			}
		}
		for _, v := range page.Versions {
			old(v.Key, v.VersionId, v.LastModified)
		}
		for _, m := range page.DeleteMarkers {
			old(m.Key, m.VersionId, m.LastModified)
		}
		if len(ids) == 0 {
			continue
		}
		// A page holds at most 1,000 entries, a batch delete's limit.
		out, err := admin.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: &bucket, Delete: &types.Delete{Objects: ids}})
		if err != nil {
			return err
		}
		if len(out.Errors) > 0 {
			e := out.Errors[0]
			return fmt.Errorf("%d keys not deleted, first %s: %s %s", len(out.Errors), aws.ToString(e.Key), aws.ToString(e.Code), aws.ToString(e.Message))
		}
	}
	return nil
}
