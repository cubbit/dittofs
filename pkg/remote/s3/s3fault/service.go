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
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// Target is the S3 service a row runs against: a production service named by the
// DITTOFS_TEST_S3_* variables, or LocalStack when DITTOFS_TEST_S3_ENDPOINT is unset.
type Target struct {
	Service, Endpoint, Region    string
	AccessKeyID, SecretAccessKey string
	Roots                        *x509.CertPool // nil: the system's roots
	// Bucket's disposable namespaces are fresh prefixes of it, each starting
	// with dittofs-test-, the only keys of it the sweep deletes.
	Bucket string
	Admin  *s3.Client // reaches the service without the fault transport
}

// String names the target without its credentials, so a target printed into
// a failure or a log leaks neither.
func (t Target) String() string {
	return fmt.Sprintf("%s at %s (region %s, bucket %s)", t.Service, t.Endpoint, t.Region, t.Bucket)
}

// GoString is String, so %#v leaks no credential either.
func (t Target) GoString() string { return t.String() }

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
//
// decision: the sweep deletes keys in the target's bucket only under this
// prefix, so a namespace a row makes there under any other name outlives a
// killed run. Withdraw it once the namespaces are minted here rather than
// by each row.
const testPrefix = "dittofs-test-"

// sweepAge is how old a leftover must be before the sweep deletes it: no run
// lasts longer, so anything older belongs to a run that was killed.
//
// ponytail: a constant that must stay at least the go test -timeout of the
// suite that runs the production rows, kept in step by hand. Derive it from
// that timeout once the suite's entry exists.
const sweepAge = 3 * time.Hour

// sweepTimeout bounds one sweep, which runs outside any one test's context.
const sweepTimeout = 10 * time.Minute

// Service is the target the DITTOFS_TEST_S3_* variables name, or LocalStack's
// with DITTOFS_TEST_S3_ENDPOINT unset. A production target's bucket is the
// caller's own; LocalStack's is a fresh bucket of the test's. Its first call
// on a bucket in a test binary sweeps what killed runs left there.
func Service(tb testing.TB) Target {
	tb.Helper()
	return serviceOn(tb, os.Getenv, testPrefix, time.Now().Add(-sweepAge))
}

// serviceOn is Service over lookup, sweeping what is under prefix and older
// than before.
func serviceOn(tb testing.TB, lookup func(string) string, prefix string, before time.Time) Target {
	tb.Helper()
	t, err := readVars(lookup)
	if err != nil {
		tb.Fatal(err)
	}
	if t.Endpoint == "" {
		t = Emulator(tb)
	} else {
		t.Admin = adminClient(tb, t)
	}
	key := t.Endpoint + "/" + t.Bucket + "/" + prefix
	sweeps.Lock()
	err, done := sweeps.done[key]
	if !done {
		// Not the caller's context: a cancelled test must not leave its
		// cancellation cached for every later call.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(tb.Context()), sweepTimeout)
		err = sweep(ctx, t.Admin, t.Region, t.Bucket, prefix, before)
		cancel()
		if err == nil {
			sweeps.done[key] = nil
		}
	}
	sweeps.Unlock()
	if err != nil {
		tb.Fatalf("sweeping the leftovers on %s: %v", t, err)
	}
	return t
}

// sweeps records the buckets swept in this test binary, by endpoint, bucket
// and prefix, so each is swept once, and a test that reaches LocalStack does
// not stand in for a production service's sweep. A failed sweep is not
// recorded, so the next call tries again.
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
// empty value is an unset one. With all six unset the target is zero,
// LocalStack's to fill; with any set, all six are required, since a half-set
// run is a mistake, not an absent service, and a misspelled endpoint must
// not send a production run to LocalStack.
func readVars(lookup func(string) string) (Target, error) {
	t := Target{
		Service: lookup(envService), Endpoint: lookup(envEndpoint), Region: lookup(envRegion),
		AccessKeyID: lookup(envKeyID), SecretAccessKey: lookup(envSecret), Bucket: lookup(envBucket),
	}
	if t == (Target{}) {
		return Target{}, nil
	}
	if t.Endpoint == "" {
		return Target{}, fmt.Errorf("%s is not set but other DITTOFS_TEST_S3_* variables are: set it to the production endpoint, or unset them all for LocalStack", envEndpoint)
	}
	for _, v := range []struct{ name, value string }{
		{envService, t.Service}, {envRegion, t.Region}, {envKeyID, t.AccessKeyID},
		{envSecret, t.SecretAccessKey}, {envBucket, t.Bucket},
	} {
		if v.value == "" {
			return Target{}, fmt.Errorf("%s is set but %s is not", envEndpoint, v.name)
		}
	}
	if t.Service == "localstack" {
		return Target{}, fmt.Errorf("%s is localstack, the name of the emulator's target: name the production service", envService)
	}
	return t, nil
}

// adminClient is an SDK client on the target, with the target's credentials
// and roots, outside any fault transport; its idle connections close at the
// test's end. On LocalStack it never retries, so a test sees each answer;
// on a production service it takes the SDK's retries, so one throttled
// answer does not fail a sweep or a cleanup.
func adminClient(tb testing.TB, t Target) *s3.Client {
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: t.Roots}}
	tb.Cleanup(tr.CloseIdleConnections) // runs after the cleanups registered later
	o := s3.Options{
		Region:       t.Region,
		BaseEndpoint: aws.String(t.Endpoint),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(t.AccessKeyID, t.SecretAccessKey, ""),
		// The checksums a test sends are its own, as the store's are.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		HTTPClient:                 &http.Client{Timeout: 30 * time.Second, Transport: tr},
	}
	if !t.Production() {
		o.Retryer = aws.NopRetryer{}
	}
	return s3.New(o)
}

// sweep deletes what a killed run left behind, older than before: every
// bucket in region named with prefix but bucket itself, and every version
// and delete marker under prefix in bucket. A run's own leftovers are
// younger than before, so a run still going keeps them.
func sweep(ctx context.Context, admin *s3.Client, region, bucket, prefix string, before time.Time) error {
	pages := s3.NewListBucketsPaginator(admin, &s3.ListBucketsInput{Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("listing buckets: %w", err)
		}
		for _, b := range page.Buckets {
			name := aws.ToString(b.Name)
			// The prefix is checked here too, since a service may ignore it;
			// a bucket in another region is another run's to sweep.
			if name == bucket || !strings.HasPrefix(name, prefix) || !olderThan(b.CreationDate, before) ||
				(b.BucketRegion != nil && *b.BucketRegion != region) {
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

// olderThan reports whether the service's time t is before before. A time
// the service left out counts as young, so a service that sends none has
// nothing swept rather than everything.
func olderThan(t *time.Time, before time.Time) bool {
	return t != nil && !t.IsZero() && t.Before(before)
}

// deleteVersions deletes every version and delete marker under prefix in
// bucket older than before, or all of them when before is zero.
func deleteVersions(ctx context.Context, admin *s3.Client, bucket, prefix string, before time.Time) error {
	pages := s3.NewListObjectVersionsPaginator(admin, &s3.ListObjectVersionsInput{Bucket: &bucket, Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		var ids []types.ObjectIdentifier
		add := func(key, version *string, modified *time.Time) {
			if before.IsZero() || olderThan(modified, before) {
				ids = append(ids, types.ObjectIdentifier{Key: key, VersionId: version})
			}
		}
		for _, v := range page.Versions {
			add(v.Key, v.VersionId, v.LastModified)
		}
		for _, m := range page.DeleteMarkers {
			add(m.Key, m.VersionId, m.LastModified)
		}
		if len(ids) == 0 {
			continue
		}
		// A page holds at most 1,000 entries, a batch delete's limit.
		out, err := admin.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: &bucket, Delete: &types.Delete{Objects: ids}}, md5Only)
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

// md5Only makes a DeleteObjects request carry Content-MD5 and no other
// checksum header, as the store's batch delete does, since services disagree
// on which checksum they accept on it (RFC 4 Appendix B). The SDK adds a
// CRC32 of its own even at WhenRequired, so its middleware is removed by ID,
// which fails the call before it is sent if the SDK ever renames it.
func md5Only(o *s3.Options) {
	o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
		if _, err := st.Finalize.Remove("AWSChecksum:ComputeInputPayloadChecksum"); err != nil {
			return err
		}
		return smithyhttp.AddContentChecksumMiddleware(st)
	})
}
