//go:build integration

package s3fault

import (
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"golang.org/x/sync/errgroup"

	"github.com/cubbit/dittofs/pkg/remote/s3/internal/endpoint"
)

// These rows run on whatever target Service names: LocalStack in
// integration, and the production service the DITTOFS_TEST_S3_* variables
// name when they are set.

// With every variable unset, Service is LocalStack's endpoint and transport,
// with its dial pinned there, and a bucket that exists there.
func TestServiceWithoutTheVariablesIsLocalStack(t *testing.T) {
	at, _ := LocalStack(t)
	for _, k := range []string{envService, envEndpoint, envRegion, envKeyID, envSecret, envBucket, envProfile, envLedger} {
		t.Setenv(k, "")
	}

	got := Service(t)
	if got.Endpoint != at || got.Transport == nil || got.Production() {
		t.Fatalf("Service with the variables unset: endpoint %q, transport %v, production %v; want LocalStack's %q, its transport, not production",
			got.Endpoint, got.Transport != nil, got.Production(), at)
	}
	if !exists(t, got.Admin, got.Bucket) {
		t.Fatalf("bucket %s on LocalStack: missing, want the target's bucket to exist", got.Bucket)
	} // The template's dial is LocalStack's pinned one: it refuses any other
	// address before dialing.
	if got.Transport.DialContext == nil {
		t.Fatalf("Service's transport on LocalStack has no dial, want the one pinned to LocalStack")
	}
	if conn, err := got.Transport.DialContext(t.Context(), "tcp", "example.invalid:443"); err == nil {
		_ = conn.Close()
		t.Fatalf("Service's transport dialed example.invalid:443, want a refusal of any address but LocalStack's")
	}
}

// Emulator, and FreshBucket on it, reach LocalStack with a production
// service's variables set.
func TestEmulatorIgnoresTheVariables(t *testing.T) {
	at, _ := LocalStack(t)
	for k, v := range map[string]string{
		envService: "elsewhere", envEndpoint: "https://s3.invalid", envRegion: "elsewhere-1",
		envKeyID: "AKIDFAKE", envSecret: "fake-secret", envBucket: "elsewhere",
	} {
		t.Setenv(k, v)
	}

	e := Emulator(t)
	if e.Endpoint != at || e.Production() {
		t.Fatalf("Emulator with the variables set: endpoint %q, production %v; want LocalStack's %q, not production", e.Endpoint, e.Production(), at)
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
		t.Fatalf("Service with %s=%s: %s, production %v; want that endpoint, production", envEndpoint, endpoint.Shown(want), target, target.Production())
	}
	var names []string
	t.Run("two", func(t *testing.T) {
		for range 2 {
			b := FreshBucket(t, target)
			names = append(names, b.Name)
			if !Fresh(b.Name) {
				t.Fatalf("FreshBucket named %q, want a name in the shape the sweep reaches", b.Name)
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

// Two Namespace calls give two prefixes of the target's bucket under the one
// the sweep deletes, and neither outlives its test, even with versions and a
// delete marker left under it.
func TestNamespacesAreDistinctAndEmptied(t *testing.T) {
	target := Service(t)
	if target.Production() {
		// The target's bucket is the runner's own, whose versioning is its
		// owner's to set.
		target.Bucket = FreshBucket(t, target).Name
	}
	versioned(t, target.Admin, target.Bucket)
	var names []string
	t.Run("two", func(t *testing.T) {
		for range 2 {
			ns := target.Namespace(t)
			names = append(names, ns)
			if !strings.HasPrefix(ns, testPrefix) || !strings.HasSuffix(ns, "/") {
				t.Fatalf("Namespace %q, want a prefix under %s ending in a slash", ns, testPrefix)
			}
			putVersions(t, target.Admin, target.Bucket, ns+"k")
		}
	})
	if len(names) != 2 || names[0] == names[1] {
		t.Fatalf("two Namespace calls gave %q, want two distinct prefixes", names)
	}
	for _, ns := range names {
		out, err := target.Admin.ListObjectVersions(t.Context(), &s3.ListObjectVersionsInput{Bucket: &target.Bucket, Prefix: &ns})
		if err != nil {
			t.Fatalf("listing the versions under %s: %v", ns, err)
		}
		if n := len(out.Versions) + len(out.DeleteMarkers); n != 0 {
			t.Errorf("namespace %s of %s after its test: %d versions and delete markers, want none", ns, target.Bucket, n)
		}
	}
}

// The sweep deletes the leftover buckets and keys under its prefix that are
// older than its cutoff, and keeps every younger one, the bucket it sweeps
// keys in, and every key outside the prefix. The cutoff stands for the
// clock: before the leftovers were made they are another run's, still
// going; after, a killed run's.
func TestSweepDeletesOnlyOldLeftoversUnderItsPrefix(t *testing.T) {
	target := sweepTarget(t)
	admin := target.Admin
	prefix := ownPrefix()
	own, leftover := ownName(prefix), ownName(prefix)
	for _, name := range []string{own, leftover} {
		createBucket(t, target, name)
		versioned(t, admin, name)
	}
	waitListed(t, admin, prefix, leftover)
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
	target := sweepTarget(t)
	prefix := ownPrefix()
	first, second := ownName(prefix), ownName(prefix)
	createBucket(t, target, first)
	waitListed(t, target.Admin, prefix, first)

	// The cutoff an hour ahead stands for the clock past a killed run's age.
	got := serviceOn(t, os.Getenv, testTimeout(), prefix, time.Now().Add(time.Hour), systemTransport, nil)
	if !gone(t, got.Admin, first) {
		t.Fatalf("after the first Service call: bucket %s kept, want the sweep to have deleted it", first)
	}

	createBucket(t, target, second)
	got = serviceOn(t, os.Getenv, testTimeout(), prefix, time.Now().Add(time.Hour), systemTransport, nil)
	if !got.Production() {
		// LocalStack's target is a fresh bucket each call, which the sweep
		// keys on, so a second call sweeps again there.
		return
	}
	if !exists(t, got.Admin, second) {
		t.Fatalf("after the second Service call: bucket %s deleted, want the sweep run only once per bucket", second)
	}
}

// sweepTarget is Service's target for a row that runs the sweep, which lists
// the account's buckets. It skips on a run keeping a ledger, which lists no
// bucket it did not make.
func sweepTarget(t *testing.T) Target {
	t.Helper()
	target := Service(t)
	if target.Ledger != "" {
		t.Skipf("%s is set: this run lists no bucket it did not make, and the sweep lists the account's", envLedger)
	}
	return target
}

// ownPrefix is a prefix under testPrefix of this test's own, so the sweeps a
// test runs reach no other run's leftovers.
func ownPrefix() string {
	return testPrefix + strings.ToLower(rand.Text()[:8])
}

// ownName is a bucket name under prefix in FreshBucket's shape, which the
// sweep reaches.
func ownName(prefix string) string {
	return prefix + strings.ToLower(rand.Text())[:freshLen-(len(prefix)-len(testPrefix))]
}

// faulted is target with its Admin through an s3fault transport, which it
// returns.
func faulted(t *testing.T, target Target) (Target, *Transport) {
	t.Helper()
	var tr *Transport
	target.Admin = adminClientVia(t, target, func(rt http.RoundTripper) http.RoundTripper { tr = New(rt, nil); return tr })
	return target, tr
}

// waitListed polls until ListBuckets under prefix names bucket, for a minute at
// most, since a production service may list a new bucket a while later.
func waitListed(t *testing.T, admin *s3.Client, prefix, bucket string) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		out, err := admin.ListBuckets(t.Context(), &s3.ListBucketsInput{Prefix: &prefix})
		if err != nil {
			t.Fatalf("ListBuckets %s: %v", prefix, err)
		}
		for _, b := range out.Buckets {
			if aws.ToString(b.Name) == bucket {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("ListBuckets %s after a minute: %s not listed, want it listed", prefix, bucket)
		}
	}
}

// A leftover the sweep cannot delete does not stop it: the other leftover is
// deleted, and the error names the one kept.
func TestSweepGoesPastALeftoverItCannotDelete(t *testing.T) {
	target := sweepTarget(t)
	ft, tr := faulted(t, target)
	prefix := ownPrefix()
	own, a, b := ownName(prefix), ownName(prefix), ownName(prefix)
	for _, name := range []string{own, a, b} {
		createBucket(t, target, name)
	}
	waitListed(t, target.Admin, prefix, a)
	waitListed(t, target.Admin, prefix, b)
	tr.Inject(Rule{Op: "DeleteBucket", Times: 1}, Answer(http.StatusConflict, "BucketNotEmpty", nil))

	err := sweep(t.Context(), ft.Admin, target.Region, own, prefix, time.Now().Add(time.Hour))
	if err == nil {
		t.Fatalf("sweep with one leftover's DeleteBucket refused: nil error, want one naming it")
	}
	kept, deleted := a, b
	if !exists(t, target.Admin, a) {
		kept, deleted = b, a
	}
	if !strings.Contains(err.Error(), kept) {
		t.Errorf("sweep error %q, want it to name %s, the leftover kept", err, kept)
	}
	if !gone(t, target.Admin, deleted) {
		t.Errorf("after the sweep: bucket %s kept, want the sweep to have gone past %s and deleted it", deleted, kept)
	}
}

// noRegion drops every BucketRegion from a ListBuckets reply, as a service
// that lists none does.
type noRegion struct{}

func (noRegion) before(req *http.Request, _, _ string) (*http.Request, *http.Response) {
	return req, nil
}

func (noRegion) after(resp *http.Response) (*http.Response, error) {
	return rewriteBody(resp, func(b []byte) ([]byte, error) {
		return regexp.MustCompile(`<BucketRegion>[^<]*</BucketRegion>`).ReplaceAll(b, nil), nil
	})
}

// noRegionFilter drops ListBuckets' bucket-region query, as a service that
// ignores the filter does, so every region's buckets are listed.
type noRegionFilter struct{}

func (noRegionFilter) before(req *http.Request, _, _ string) (*http.Request, *http.Response) {
	out := req.Clone(req.Context())
	q := out.URL.Query()
	q.Del("bucket-region")
	out.URL.RawQuery = q.Encode()
	return out, nil
}

func (noRegionFilter) after(resp *http.Response) (*http.Response, error) { return resp, nil }

// On a service that ignores the region filter, the sweep keeps an old
// leftover in another region and deletes the one in the target's. On
// LocalStack only: noRegionFilter drops the bucket-region query from a
// signed request, which a service that checks signatures refuses.
func TestSweepKeepsALeftoverInAnotherRegion(t *testing.T) {
	target := Emulator(t)
	ft, tr := faulted(t, target)
	elsewhere := target
	elsewhere.Region = "eu-west-1"
	prefix := ownPrefix()
	own, here, there := ownName(prefix), ownName(prefix), ownName(prefix)
	createBucket(t, target, own)
	createBucket(t, target, here)
	createBucket(t, elsewhere, there)
	waitListed(t, target.Admin, prefix, here)
	waitListed(t, target.Admin, prefix, there)
	tr.Inject(Rule{Op: "ListBuckets"}, noRegionFilter{})

	if err := sweep(t.Context(), ft.Admin, target.Region, own, prefix, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("sweep with the region filter ignored: %v", err)
	}
	if !exists(t, target.Admin, there) {
		t.Errorf("after a sweep in %s: bucket %s in eu-west-1 deleted, want it kept", target.Region, there)
	}
	if !gone(t, target.Admin, here) {
		t.Errorf("after a sweep in %s: bucket %s in its region kept, want it deleted", target.Region, here)
	}
}

// A leftover listed with no region is located before it is judged: the
// sweep asks GetBucketLocation and deletes it, being in the target's region.
func TestSweepLocatesALeftoverListedWithNoRegion(t *testing.T) {
	target := sweepTarget(t)
	ft, tr := faulted(t, target)
	prefix := ownPrefix()
	own, leftover := ownName(prefix), ownName(prefix)
	for _, name := range []string{own, leftover} {
		createBucket(t, target, name)
	}
	waitListed(t, target.Admin, prefix, leftover)
	tr.Inject(Rule{Op: "ListBuckets"}, noRegion{})

	if err := sweep(t.Context(), ft.Admin, target.Region, own, prefix, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("sweep with no region listed: %v", err)
	}
	if !gone(t, target.Admin, leftover) {
		t.Errorf("after a sweep whose listing named no region: bucket %s kept, want it located and deleted", leftover)
	}
	if !slices.ContainsFunc(tr.Requests(), func(r Request) bool { return r.Op == "GetBucketLocation" }) {
		t.Errorf("sweep with no region listed sent no GetBucketLocation, want the leftover located")
	}
}

// inRegion judges a bucket listed with no region by the region
// GetBucketLocation answers: one in another region is out, one in the
// target's is in. On LocalStack, which takes a bucket in any region.
func TestInRegionLocatesABucketListedWithNoRegion(t *testing.T) {
	target := Emulator(t)
	elsewhere := target
	elsewhere.Region = "eu-west-1"
	prefix := ownPrefix()
	here, there := ownName(prefix), ownName(prefix)
	createBucket(t, target, here)
	createBucket(t, elsewhere, there)

	for _, c := range []struct {
		name string
		want bool
	}{{here, true}, {there, false}} {
		got, err := inRegion(t.Context(), target.Admin, types.Bucket{Name: aws.String(c.name)}, target.Region)
		if err != nil || got != c.want {
			t.Errorf("inRegion(%s, listed with no region, %s) = %v, %v; want %v, nil", c.name, target.Region, got, err, c.want)
		}
	}
}

// A leftover listed with no region that is gone by the time the sweep
// locates it counts as swept.
func TestSweepTakesALeftoverGoneBeforeItIsLocatedAsSwept(t *testing.T) {
	target := sweepTarget(t)
	ft, tr := faulted(t, target)
	prefix := ownPrefix()
	own, leftover := ownName(prefix), ownName(prefix)
	for _, name := range []string{own, leftover} {
		createBucket(t, target, name)
	}
	waitListed(t, target.Admin, prefix, leftover)
	tr.Inject(Rule{Op: "ListBuckets"}, noRegion{})
	tr.Inject(Rule{Op: "GetBucketLocation", Times: 1}, Answer(http.StatusNotFound, "NoSuchBucket", nil))

	if err := sweep(t.Context(), ft.Admin, target.Region, own, prefix, time.Now().Add(time.Hour)); err != nil {
		t.Errorf("sweep of a leftover whose GetBucketLocation answered NoSuchBucket: %v, want nil", err)
	}
}

// A leftover gone by the time the sweep deletes it, as one another sweep
// deleted, counts as swept.
func TestSweepTakesALeftoverGoneAsSwept(t *testing.T) {
	target := sweepTarget(t)
	ft, tr := faulted(t, target)
	prefix := ownPrefix()
	own, leftover := ownName(prefix), ownName(prefix)
	for _, name := range []string{own, leftover} {
		createBucket(t, target, name)
	}
	waitListed(t, target.Admin, prefix, leftover)
	tr.Inject(Rule{Op: "DeleteBucket", Times: 1}, Answer(http.StatusNotFound, "NoSuchBucket", nil))

	if err := sweep(t.Context(), ft.Admin, target.Region, own, prefix, time.Now().Add(time.Hour)); err != nil {
		t.Errorf("sweep of a leftover answered NoSuchBucket: %v, want nil", err)
	}
}

// The sweep keeps an old bucket under its prefix that FreshBucket did not
// make, as a runner's hand-made one.
func TestSweepKeepsABucketNotInFreshBucketsShape(t *testing.T) {
	target := sweepTarget(t)
	prefix := ownPrefix()
	own, handMade := ownName(prefix), prefix+"-runner"
	for _, name := range []string{own, handMade} {
		createBucket(t, target, name)
	}
	waitListed(t, target.Admin, prefix, handMade)

	if err := sweep(t.Context(), target.Admin, target.Region, own, prefix, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if !exists(t, target.Admin, handMade) {
		t.Errorf("after the sweep: bucket %s, not in FreshBucket's shape, deleted, want it kept", handMade)
	}
}

// A create answered BucketAlreadyOwnedByYou, as a retry is once the first
// attempt's reply was lost, made the bucket, and it is removed at cleanup.
func TestCreateBucketTakesAlreadyOwnedAsCreated(t *testing.T) {
	target := Service(t)
	ft, tr := faulted(t, target)
	name := ownName(ownPrefix())
	t.Run("create", func(t *testing.T) {
		// The first attempt, whose reply was lost, made the bucket.
		in := &s3.CreateBucketInput{Bucket: &name}
		if target.Region != "us-east-1" {
			in.CreateBucketConfiguration = &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraint(target.Region)}
		}
		if _, err := target.Admin.CreateBucket(t.Context(), in); err != nil {
			t.Fatalf("CreateBucket %s: %v", name, err)
		}
		tr.Inject(Rule{Op: "CreateBucket", Times: 1}, Answer(http.StatusConflict, "BucketAlreadyOwnedByYou", nil))
		createBucket(t, ft, name)
	})
	if !gone(t, target.Admin, name) {
		t.Errorf("bucket %s after its test: still there, want it removed", name)
	}
}

// deadlines is a transport that passes each request on and keeps, for each
// DeleteObjects, the deadline its context carried and when it was sent.
type deadlines struct {
	next http.RoundTripper
	mu   sync.Mutex
	got  []sentWithin
}

type sentWithin struct{ sent, deadline time.Time }

func (d *deadlines) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && req.URL.Query().Has("delete") {
		dl, _ := req.Context().Deadline()
		d.mu.Lock()
		d.got = append(d.got, sentWithin{time.Now(), dl})
		d.mu.Unlock()
	}
	return d.next.RoundTrip(req)
}

// A deletion of several pages gives each page its own deadline, pageTimeout
// from when it starts, and none to the whole: each batch delete carries a
// later deadline than the one before, so no shared deadline caps a cleanup of
// many pages.
func TestDeleteVersionsGivesEachPageItsOwnDeadline(t *testing.T) {
	target := Service(t)
	b := FreshBucket(t, target)
	const keys = 2*batchLimit + 1 // three pages
	var g errgroup.Group
	g.SetLimit(16)
	for i := range keys {
		g.Go(func() error {
			_, err := target.Admin.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &b.Name, Key: aws.String(fmt.Sprintf("k%05d", i)), Body: strings.NewReader("")})
			return err
		})
	}
	if err := g.Wait(); err != nil {
		t.Fatalf("putting %d keys: %v", keys, err)
	}

	rec := &deadlines{}
	admin := adminClientVia(t, target, func(rt http.RoundTripper) http.RoundTripper { rec.next = rt; return rec })
	if err := deleteVersions(t.Context(), admin, b.Name, "", time.Time{}); err != nil {
		t.Fatalf("deleteVersions of %d keys: %v", keys, err)
	}

	if len(rec.got) != 3 {
		t.Fatalf("batch deletes sent: %d, want 3, one a page", len(rec.got))
	}
	for i, s := range rec.got {
		if s.deadline.IsZero() || s.deadline.Sub(s.sent) > pageTimeout {
			t.Errorf("batch delete %d: deadline %v after it was sent, want one of at most %v", i, s.deadline.Sub(s.sent), pageTimeout)
		}
		if i > 0 && !s.deadline.After(rec.got[i-1].deadline) {
			t.Errorf("batch delete %d's deadline is not after delete %d's: the pages share one deadline", i, i-1)
		}
	}
	out, err := target.Admin.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: &b.Name})
	if err != nil || len(out.Contents) != 0 {
		t.Errorf("after deleteVersions: %d keys left (%v), want none", len(out.Contents), err)
	}
}

// The sweep's and the cleanup's DeleteObjects carry Content-MD5 and no other
// checksum header, which LocalStack would accept missing.
func TestDeleteVersionsSendsContentMD5Only(t *testing.T) {
	target := Service(t)
	ft, tr := faulted(t, target)
	b := FreshBucket(t, target)
	versioned(t, target.Admin, b.Name)
	putVersions(t, target.Admin, b.Name, "k")

	if err := deleteVersions(t.Context(), ft.Admin, b.Name, "", time.Time{}); err != nil {
		t.Fatalf("deleteVersions: %v", err)
	}
	var n int
	for _, r := range tr.Requests() {
		if r.Op != "DeleteObjects" {
			continue
		}
		n++
		if r.Header.Get("Content-MD5") == "" {
			t.Errorf("DeleteObjects headers %v: no Content-MD5, want one", slices.Sorted(maps.Keys(r.Header)))
		}
		for h := range r.Header {
			if strings.HasPrefix(strings.ToLower(h), "x-amz-checksum-") {
				t.Errorf("DeleteObjects carries %s, want no checksum header but Content-MD5", h)
			}
		}
	}
	// At least one: an SDK retry on a production service sends it again.
	if n == 0 {
		t.Errorf("deleteVersions sent no DeleteObjects, want at least 1")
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
