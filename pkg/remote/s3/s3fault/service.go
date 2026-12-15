package s3fault

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/cubbit/dittofs/pkg/remote/s3/internal/endpoint"
)

// Target is the S3 service a row runs against: a production service named by the
// DITTOFS_TEST_S3_* variables, or LocalStack when none of them is set.
type Target struct {
	Service, Endpoint, Region string
	AccessKeyID               secret // Value() is the credential; prints masked
	SecretAccessKey           secret // Value() is the credential; prints masked
	// Transport is the template each client of the target clones. Service
	// and Emulator always set it: on LocalStack, its roots and the dial
	// pinned to it; on a production service, the system's roots over
	// HTTP/1.1, as the store's client. A hand-built target's nil is the
	// latter. It holds functions, so it is left out of JSON.
	Transport *http.Transport `json:"-"`
	// Bucket's disposable namespaces are fresh prefixes of it, each starting
	// with dittofs-test-, the only keys of it the sweep deletes.
	Bucket string
	// Ledger is envLedger's file, or empty.
	Ledger string
	Admin  *s3.Client // reaches the service without the fault transport
}

// String names the target without its credentials, its endpoint as
// endpoint.Shown prints it.
func (t Target) String() string {
	return fmt.Sprintf("%s at %s (region %s, bucket %s)", t.Service, endpoint.Shown(t.Endpoint), t.Region, t.Bucket)
}

// Format prints String whatever the verb, so a target printed into a
// failure, held in another value too, names neither credential nor an
// endpoint that may hold one.
//
// decision: a target held in an unexported field of another value still
// prints its endpoint whole under %v, since fmt calls no method on a value it
// reaches that way; its credentials stay masked, being secrets behind a
// pointer. readVars and LocalStack refuse every endpoint Shown would mask, so
// only a hand-built target can hold one; withdraw this if one is ever read from
// elsewhere, by giving the endpoint a type that masks itself as secret does.
func (t Target) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, t.String()) }

// MarshalJSON encodes the target with its endpoint as String prints it, for
// display only; the credentials encode as {}, and the transport is left out.
func (t Target) MarshalJSON() ([]byte, error) {
	type plain Target // no methods, so encoding it does not recurse
	p := plain(t)
	p.Endpoint = endpoint.Shown(t.Endpoint)
	return json.Marshal(p)
}

// LogValue is String, so a log record names no credential under any handler.
func (t Target) LogValue() slog.Value { return slog.StringValue(t.String()) }

// secret is a credential that prints as a mask in every verb. It holds the
// value behind a pointer because fmt calls no method on a value it reaches
// through an unexported field, and there prints a pointer as its address.
type secret struct{ p *string }

// newSecret holds s; an empty s is the zero secret, so an unset variable
// leaves the target zero.
func newSecret(s string) secret {
	if s == "" {
		return secret{}
	}
	return secret{&s}
}

// Format prints the mask whatever the verb, or [unset] when the secret is
// empty: whether it is set, never its value.
func (s secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, endpoint.Mask(s.Value())) }

// LogValue is what Format prints, so a log record holding a credential alone
// names none either.
func (s secret) LogValue() slog.Value { return slog.StringValue(endpoint.Mask(s.Value())) }

// Value is the credential itself, for a client built from the target.
func (s secret) Value() string {
	if s.p == nil {
		return ""
	}
	return *s.p
}

// maskedCredentials gives a client the target's credentials while holding
// only their masked form, so a printed client, followed by fmt into its
// options, reaches no credential in plain text, as a static provider's
// strings would be.
type maskedCredentials struct{ id, key secret }

// Retrieve builds the credentials from the masked values on each call, and
// refuses a target missing either, so nothing is signed with an empty one.
func (c maskedCredentials) Retrieve(context.Context) (aws.Credentials, error) {
	if c.id.Value() == "" || c.key.Value() == "" {
		return aws.Credentials{}, errors.New("s3fault: the target has no access key ID or no secret access key")
	}
	return aws.Credentials{AccessKeyID: c.id.Value(), SecretAccessKey: c.key.Value(), Source: "s3fault"}, nil
}

// The variables naming a production service; with none set the target is
// LocalStack.
const (
	envService  = "DITTOFS_TEST_S3_SERVICE"
	envEndpoint = "DITTOFS_TEST_S3_ENDPOINT"
	envRegion   = "DITTOFS_TEST_S3_REGION"
	envKeyID    = "DITTOFS_TEST_S3_ACCESS_KEY_ID"
	envSecret   = "DITTOFS_TEST_S3_SECRET_ACCESS_KEY"
	envBucket   = "DITTOFS_TEST_S3_BUCKET"
	// envLedger names a file each bucket createBucket makes is appended to
	// before it is made, for the run that set it to delete afterwards, even
	// when go test was killed before its cleanups ran. A production target
	// requires it, and a run that keeps one lists no bucket: Service runs no
	// sweep. Its first line is test/remote/s3run's, naming the service, which
	// alone reads it.
	envLedger = "DITTOFS_TEST_S3_LEDGER"
)

// testPrefix starts every bucket FreshBucket makes, every namespace
// Namespace makes and every key the sweep may delete in a production target's
// bucket, so the sweep reaches nothing a run did not leave.
const testPrefix = "dittofs-test-"

// sweepAge is how old a leftover must be before the sweep deletes it. A run on
// a production service must carry a go test -timeout at least clockMargin
// shorter (checkTimeout), so no run lasts as long, and anything older belongs
// to a run that was killed.
//
// decision: the age is fixed, and a production run's -timeout is refused
// above it, rather than derived from each run's own deadline, so every run's
// sweep agrees on which leftovers are a killed run's whatever -timeout each
// carries. Derive the age from the deadline once a production cell needs a
// -timeout longer than 11 h 50 min, or a cell's leftovers must go sooner
// than 12 h.
const sweepAge = 12 * time.Hour

// clockMargin is how much shorter than sweepAge a production run's -timeout
// must be: the sweep compares the runner's clock with the service's times,
// truncated to the second, so a clock running ahead must not reach a run's
// earliest leftover while the run still goes.
const clockMargin = 10 * time.Minute

// freshLen is the length of rand.Text, which follows testPrefix in the name of
// every bucket FreshBucket makes.
const freshLen = 26

// sweepTimeout bounds one sweep, which runs outside any one test's context.
const sweepTimeout = 10 * time.Minute

// Service is the target the DITTOFS_TEST_S3_* variables name, or LocalStack's
// with none of them set. A production target's bucket is the
// caller's own; LocalStack's is a fresh bucket of the test's. On LocalStack
// its first call on a bucket in a test binary sweeps what killed runs left
// there; a production target keeps a ledger instead and lists no bucket.
func Service(tb testing.TB) Target {
	tb.Helper()
	return serviceOn(tb, os.Getenv, testTimeout(), testPrefix, time.Now().Add(-sweepAge), systemTransport, nil)
}

// serviceOn is Service over lookup, for a run whose -timeout is timeout,
// sweeping what is under prefix and older than before; a production target's
// transport is transport's, and its admin client's is wrapped by wrap when it
// is not nil.
func serviceOn(tb testing.TB, lookup func(string) string, timeout time.Duration, prefix string, before time.Time,
	transport func() *http.Transport, wrap func(http.RoundTripper) http.RoundTripper) Target {
	tb.Helper()
	t, err := readVars(lookup, timeout)
	if err != nil {
		tb.Fatal(err)
	}
	if t.Endpoint == "" {
		t = Emulator(tb)
	} else {
		t.Transport = transport()
		t.Admin = adminClientVia(tb, t, wrap)
	}
	key := t.Endpoint + "/" + t.Bucket + "/" + prefix
	sweeps.Lock()
	defer sweeps.Unlock()
	// decision: a run keeping a ledger runs no sweep, since the sweep lists
	// the account's buckets and deletes leftovers of runs other than this
	// one; the run that set the ledger deletes what it made. A production
	// target always keeps one (readVars), so only LocalStack is swept.
	if !sweeps.done[key] && t.Ledger != "" {
		sweeps.done[key] = true
		// In the sweep's place, one request on the run's own bucket, so the
		// first connection to the endpoint is made here, as the sweep's is:
		// it leaves the resolver's descriptors open for the life of the
		// process, which a descriptor check started after Service would
		// otherwise take for a leak.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(tb.Context()), sweepTimeout)
		_, err := t.Admin.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &t.Bucket})
		cancel()
		if err != nil {
			tb.Fatalf("reaching the run's bucket on %s: %v", t, err)
		}
	}
	if !sweeps.done[key] {
		// Recorded whatever its outcome, so a leftover the sweep cannot
		// delete is reported once, not retried, and failed, by every call.
		sweeps.done[key] = true
		// Not the caller's context: a cancelled test must not leave its
		// cancellation cached for every later call.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(tb.Context()), sweepTimeout)
		err := sweep(ctx, t.Admin, t.Region, t.Bucket, prefix, before)
		cancel()
		if err != nil {
			// decision: a failed sweep is logged, never a failure: a leftover
			// it cannot delete, as a version under object-lock retention, is
			// no fault of the test that happened to sweep. Make it an error
			// if leftovers are ever seen piling up unnoticed.
			tb.Logf("sweeping the leftovers on %s: %v", t, err)
		}
	}
	return t
}

// sweeps records, by endpoint, bucket and prefix, the buckets this test
// binary swept, or on a run keeping a ledger reached in the sweep's place, so
// a production run's bucket is reached once. LocalStack's bucket is fresh each
// call, so each call there sweeps.
var sweeps = struct {
	sync.Mutex
	done map[string]bool
}{done: map[string]bool{}}

// testTimeout is the binary's go test -timeout; 0 when there is none.
func testTimeout() time.Duration {
	f := flag.Lookup("test.timeout")
	if f == nil {
		return 0
	}
	d, _ := f.Value.(flag.Getter).Get().(time.Duration)
	return d
}

// checkTimeout refuses a run on a production service whose -timeout is none
// or longer than sweepAge less clockMargin, the bound the sweep once needed
// and readVars keeps on a run's bill.
func checkTimeout(d time.Duration) error {
	if longest := sweepAge - clockMargin; d <= 0 || d > longest {
		return fmt.Errorf("go test -timeout is %v; set one of at most %v, %v short of the age past which another run's sweep deletes this run's buckets",
			d, longest, clockMargin)
	}
	return nil
}

// LocalStack's region and credentials, which every client of it here uses.
const (
	emulatorRegion = "us-east-1"
	emulatorKeyID  = "test"
	emulatorSecret = "test"
)

// Emulator is LocalStack's target whatever the variables say, with a fresh
// bucket of the test's as its bucket. It skips or fails as LocalStack does
// when LocalStack's endpoint is unset.
func Emulator(tb testing.TB) Target {
	tb.Helper()
	at, transport := LocalStack(tb)
	t := Target{
		Service: "localstack", Endpoint: at, Region: emulatorRegion,
		AccessKeyID: newSecret(emulatorKeyID), SecretAccessKey: newSecret(emulatorSecret), Transport: transport(),
	}
	t.Admin = adminClient(tb, t)
	t.Bucket = FreshBucket(tb, t).Name
	return t
}

// Production reports whether the target is a production service, not
// LocalStack.
func (t Target) Production() bool { return t.Service != "localstack" }

// Namespace is a fresh prefix of the target's bucket for a row to open its
// store under: testPrefix, a random name and a slash, so a killed run's keys
// under it are the next run's sweep's. At cleanup it deletes every version
// and delete marker under it; a cleanup that fails is an error naming it, so
// a leak is seen.
func (t Target) Namespace(tb testing.TB) string {
	tb.Helper()
	// rand.Text is base32, so lowered it is FreshBucket's shape too.
	ns := testPrefix + strings.ToLower(rand.Text()) + "/"
	tb.Cleanup(func() {
		// No deadline but each page's: a namespace may hold many pages.
		if err := deleteVersions(context.Background(), t.Admin, t.Bucket, ns, time.Time{}); err != nil {
			tb.Errorf("deleting the namespace %s of bucket %s: %v", ns, t.Bucket, err)
		}
	})
	return ns
}

// readVars reads the production target's variables through lookup, where an
// empty value is an unset one. With all of them unset the target is zero,
// LocalStack's to fill; with any set, all six are required, since a half-set
// run is a mistake, not an absent service, and a misspelled endpoint must
// not send a production run to LocalStack. envProfile may stand for the two
// keys, which are then loaded from the source it names; naming both is
// refused, as a run whose keys come from two places is a mistake too. A
// production target also needs an endpoint endpoint.Check accepts, a ledger
// (envLedger), and a run whose -timeout, timeout, checkTimeout accepts.
func readVars(lookup func(string) string, timeout time.Duration) (Target, error) {
	t := Target{
		Service: lookup(envService), Endpoint: lookup(envEndpoint), Region: lookup(envRegion),
		AccessKeyID: newSecret(lookup(envKeyID)), SecretAccessKey: newSecret(lookup(envSecret)), Bucket: lookup(envBucket),
		Ledger: lookup(envLedger),
	}
	source := lookup(envProfile)
	if t == (Target{}) && source == "" {
		return Target{}, nil
	}
	if t.Endpoint == "" {
		return Target{}, fmt.Errorf("%s is not set but other DITTOFS_TEST_S3_* variables are; set it, or unset them all for LocalStack", envEndpoint)
	}
	for _, v := range []struct{ name, value string }{{envService, t.Service}, {envRegion, t.Region}, {envBucket, t.Bucket}} {
		if v.value == "" {
			return Target{}, fmt.Errorf("%s is set but %s is not", envEndpoint, v.name)
		}
	}
	if err := endpoint.Check(t.Endpoint); err != nil {
		return Target{}, fmt.Errorf("%s %w: a production run signs its requests and sends its data over it", envEndpoint, err)
	}
	if strings.HasPrefix(t.Bucket, testPrefix) {
		return Target{}, fmt.Errorf("%s %q starts with %s, which the sweep deletes: name another bucket", envBucket, t.Bucket, testPrefix)
	}
	if t.Service == "localstack" {
		return Target{}, fmt.Errorf("%s is localstack, the name of the emulator's target: name the production service", envService)
	}
	if t.Ledger == "" {
		return Target{}, fmt.Errorf("%s is not set: a production run keeps a ledger of the buckets it makes, so it never lists the account's; run it through test/remote/run.sh", envLedger)
	}
	// decision: a production run no longer sweeps, so the sweep's reason for
	// this cap is gone; it is kept only as a bound on a run's bill. Lift it
	// once a production run needs longer.
	if err := checkTimeout(timeout); err != nil {
		return Target{}, fmt.Errorf("a run on %s: %w", t, err)
	}
	id, key, err := Keys(lookup)
	if err != nil {
		return Target{}, fmt.Errorf("a run on %s: %w", t, err)
	}
	t.AccessKeyID, t.SecretAccessKey = newSecret(id), newSecret(key)
	return t, nil
}

// Keys is the access key ID and secret a production run's variables name,
// through lookup: loaded from envProfile's source when it is set, or else
// envKeyID's and envSecret's values. It refuses both or neither, so a check
// searching output for the keys never runs with none to search for.
func Keys(lookup func(string) string) (id, key string, err error) {
	id, key, source := lookup(envKeyID), lookup(envSecret), lookup(envProfile)
	switch {
	case source != "" && (id != "" || key != ""):
		return "", "", fmt.Errorf("%s is set and so is %s or %s: name the keys' source or the keys, not both", envProfile, envKeyID, envSecret)
	case source != "":
		return keysFrom(context.Background(), source)
	case id == "":
		return "", "", fmt.Errorf("%s is not set, and neither is %s", envKeyID, envProfile)
	case key == "":
		return "", "", fmt.Errorf("%s is not set, and neither is %s", envSecret, envProfile)
	}
	return id, key, nil
}

// adminClient is an SDK client on the target, with the target's credentials
// and a clone of its transport, outside any fault transport; its idle
// connections close at the test's end. On LocalStack it never retries, so a
// test sees each answer;
// on a production service it takes the SDK's retries, so one throttled
// answer does not fail a sweep or a cleanup.
func adminClient(tb testing.TB, t Target) *s3.Client {
	return adminClientVia(tb, t, nil)
}

// systemTransport is a transport over the system's roots that stays on
// HTTP/1.1, as LocalStack's and the store's do: a non-nil TLS config turns
// off net/http's HTTP/2.
func systemTransport() *http.Transport {
	return &http.Transport{TLSClientConfig: &tls.Config{}}
}

// adminClientVia is adminClient with its transport wrapped by wrap, when it
// is not nil.
func adminClientVia(tb testing.TB, t Target, wrap func(http.RoundTripper) http.RoundTripper) *s3.Client {
	tr := systemTransport()
	if t.Transport != nil {
		tr = t.Transport.Clone()
	}
	tb.Cleanup(tr.CloseIdleConnections) // runs after the cleanups registered later
	var rt http.RoundTripper = tr
	if wrap != nil {
		rt = wrap(tr)
	}
	o := s3.Options{
		Region:       t.Region,
		BaseEndpoint: aws.String(t.Endpoint),
		UsePathStyle: true,
		Credentials:  maskedCredentials{t.AccessKeyID, t.SecretAccessKey},
		// The checksums a test sends are its own, as the store's are.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		HTTPClient:                 &http.Client{Timeout: 30 * time.Second, Transport: rt},
	}
	if !t.Production() {
		o.Retryer = aws.NopRetryer{}
	}
	return s3.New(o)
}

// sweep deletes what a killed run left behind, older than before: every
// bucket in region named with prefix in FreshBucket's shape but bucket itself,
// and every version and delete marker under prefix in bucket. A run's own
// leftovers are younger than before, so a run still going keeps them. A
// leftover it cannot delete does not stop it: it goes on to the others and
// returns every failure joined.
func sweep(ctx context.Context, admin *s3.Client, region, bucket, prefix string, before time.Time) error {
	var errs []error
	pages := s3.NewListBucketsPaginator(admin, &s3.ListBucketsInput{Prefix: aws.String(prefix), BucketRegion: aws.String(region)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("listing buckets: %w", err))
			break
		}
		for _, b := range page.Buckets {
			name := aws.ToString(b.Name)
			// The prefix and region are checked here too, since a service may
			// ignore the filters; a bucket in another region is another run's
			// to sweep.
			if name == bucket || !strings.HasPrefix(name, prefix) || !Fresh(name) || !olderThan(b.CreationDate, before) {
				continue
			}
			in, err := inRegion(ctx, admin, b, region)
			if noSuchBucket(err) {
				continue // swept by another run's sweep already
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("locating bucket %s: %w", name, err))
				continue
			}
			if !in {
				continue
			}
			err = deleteVersions(ctx, admin, name, "", time.Time{})
			if err == nil {
				_, err = admin.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &name})
			}
			// A bucket gone already was swept by another run's sweep.
			if err != nil && !noSuchBucket(err) {
				errs = append(errs, fmt.Errorf("deleting bucket %s: %w", name, err))
			}
		}
	}
	if err := deleteVersions(ctx, admin, bucket, prefix, before); err != nil {
		errs = append(errs, fmt.Errorf("deleting keys under %s in %s: %w", prefix, bucket, err))
	}
	return errors.Join(errs...)
}

// inRegion reports whether b is in region: its listed region, or, for a
// service that lists none, the one GetBucketLocation answers, where an empty
// constraint is us-east-1.
func inRegion(ctx context.Context, admin *s3.Client, b types.Bucket, region string) (bool, error) {
	if r := aws.ToString(b.BucketRegion); r != "" {
		return r == region, nil
	}
	out, err := admin.GetBucketLocation(ctx, &s3.GetBucketLocationInput{Bucket: b.Name})
	if err != nil {
		return false, err
	}
	r := string(out.LocationConstraint)
	if r == "" {
		r = "us-east-1"
	}
	return r == region, nil
}

// Fresh reports whether name has FreshBucket's shape, testPrefix and then
// freshLen characters of lowered base32, so the sweep reaches no bucket a run
// did not make.
func Fresh(name string) bool {
	rest, ok := strings.CutPrefix(name, testPrefix)
	return ok && len(rest) == freshLen && strings.Trim(rest, "abcdefghijklmnopqrstuvwxyz234567") == ""
}

// noSuchBucket reports whether err is the service's NoSuchBucket.
func noSuchBucket(err error) bool {
	apiErr, ok := errors.AsType[smithy.APIError](err)
	return ok && apiErr.ErrorCode() == "NoSuchBucket"
}

// olderThan reports whether the service's time t is before before. A time
// the service left out counts as young, so a service that sends none has
// nothing swept rather than everything.
func olderThan(t *time.Time, before time.Time) bool {
	return t != nil && !t.IsZero() && t.Before(before)
}

// pageTimeout bounds each call of a deletion: one page's listing, or one
// batch delete of up to batchLimit keys.
const pageTimeout = 10 * time.Minute

// batchLimit is the most keys one DeleteObjects takes, and so the most a
// deletion lists in a page.
const batchLimit = 1000

// deleteVersions deletes every version and delete marker under prefix in
// bucket older than before, or all of them when before is zero. Each listed
// page and each batch delete has its own deadline of pageTimeout under ctx,
// and none bounds the whole, so a prefix of many pages is deleted however long
// it takes, a page at a time.
func deleteVersions(ctx context.Context, admin *s3.Client, bucket, prefix string, before time.Time) error {
	pages := s3.NewListObjectVersionsPaginator(admin, &s3.ListObjectVersionsInput{
		Bucket: &bucket, Prefix: aws.String(prefix), MaxKeys: aws.Int32(batchLimit),
	})
	for pages.HasMorePages() {
		lctx, cancel := context.WithTimeout(ctx, pageTimeout)
		page, err := pages.NextPage(lctx)
		cancel()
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
		// Split here too, since a service may answer more than MaxKeys asks,
		// as LocalStack does.
		for batch := range slices.Chunk(ids, batchLimit) {
			if err := deleteBatch(ctx, admin, bucket, batch); err != nil {
				return err
			}
		}
	}
	return nil
}

// deleteBatch deletes ids, at most batchLimit of them, in one DeleteObjects
// under a deadline of its own.
func deleteBatch(ctx context.Context, admin *s3.Client, bucket string, ids []types.ObjectIdentifier) error {
	ctx, cancel := context.WithTimeout(ctx, pageTimeout)
	defer cancel()
	out, err := admin.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: &bucket, Delete: &types.Delete{Objects: ids}}, md5Only)
	if err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		e := out.Errors[0]
		return fmt.Errorf("%d keys not deleted, first %s: %s %s", len(out.Errors), aws.ToString(e.Key), aws.ToString(e.Code), aws.ToString(e.Message))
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
