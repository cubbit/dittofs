//go:build integration

package s3

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/s3/s3fault"
	"github.com/cubbit/dittofs/pkg/sim"
)

// openBlock is the largest block of a client whose open the tests check: above
// the conformance suite's block and a control object's bound, so the proof at
// the larger of the two shows at the block, and small enough that the two puts
// of it each open makes stay cheap.
const openBlock = 320 << 10

// checkSeed is the random source the tests seed the check namespace from,
// and checkDrawn the name it draws.
var checkSeed = []byte{0, 1, 2, 3, 4, 5, 6, 7}

const checkDrawn = "check/0001020304050607/"

// openRig is a client on the row's target, every request through a recording
// fault transport, its recorder and its log kept, and the namespace it opens,
// with the check namespace the seeded source draws under it.
type openRig struct {
	*rig
	c       *Client
	tr      *s3fault.Transport
	rec     *calls
	log     *logs
	ns      string
	checkNS string
	// lacks are the features the target itself lacks, missing from every
	// open on it however the row faults it.
	lacks []feature
}

// newOpenRig builds the rig over the target; mod changes the client's
// configuration before it is built.
func newOpenRig(t *testing.T, target targetOf, mod func(*ClientConfig)) *openRig {
	t.Helper()

	r := &openRig{rig: newRig(t, target), rec: &calls{}, log: &logs{}}
	r.ns = r.tg.Namespace(t)
	r.checkNS = r.ns + checkDrawn

	cfg := r.config()
	cfg.MaxBlockSize = openBlock
	if mod != nil {
		mod(&cfg)
	}

	r.lacks = r.probe(t).lacks

	c, err := NewClient(cfg, r.deps(slog.New(slog.NewJSONHandler(r.log, &slog.HandlerOptions{Level: slog.LevelDebug})), r.rec, &r.tr, nil))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.setCheckSources(nil, bytes.NewReader(checkSeed))
	r.c = c

	return r
}

// capabilities is every feature verdict the sink was told of.
func (c *calls) capabilities() []capability {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]capability(nil), c.caps...)
}

// open opens the rig's namespace through Open, the call the node makes, closing the store
// at cleanup.
func (r *openRig) open(t *testing.T) (remote.Store, Claim, error) {
	t.Helper()

	s, claim, err := Open(t.Context(), r.c, r.ns, remote.Mutable)
	if s != nil {
		t.Cleanup(func() { _ = s.Close() })
	}

	return s, claim, err
}

// leftUnderCheck fails t on any key the service holds under the prefix's
// check/.
func (r *openRig) leftUnderCheck(t *testing.T) {
	t.Helper()

	if keys := r.rawKeys(t, r.ns+"check/"); len(keys) != 0 {
		t.Errorf("the service holds %v under the check namespace, want nothing", keys)
	}
}

// capabilities checks the recorder holds exactly one verdict per feature, all
// for the rig's namespace, each present unless it is named in missing or
// the target lacks it.
func (r *openRig) capabilities(t *testing.T, missing ...feature) {
	t.Helper()

	got := r.rec.capabilities()
	if len(got) != int(featureCount) {
		t.Errorf("%d capability records, want one per feature, %d: %+v", len(got), featureCount, got)
	}

	for f := range featureCount {
		present := !slices.Contains(missing, f)
		if present && slices.Contains(r.lacks, f) {
			t.Logf("%s is expected missing, not present: %s itself lacks it", f, r.tg.Service)
			present = false
		}

		want := capability{r.ns, f.String(), present}
		if n := slices.Index(got, want); n < 0 {
			t.Errorf("no capability record %+v among %+v", want, got)
		}
	}
}

// lines are the log records at level, as JSON maps.
func (r *openRig) lines(t *testing.T, level string) []map[string]any {
	t.Helper()

	var out []map[string]any
	for _, rec := range r.log.records(t) {
		if rec["level"] == level {
			out = append(out, rec)
		}
	}

	return out
}

// refused checks err is the refusal naming exactly named, in check order,
// logged once at Error, and that every feature was recorded, present but for
// named and absent, features missing that refuse nothing.
func (r *openRig) refused(t *testing.T, s remote.Store, err error, named []feature, absent ...feature) {
	t.Helper()

	names := make([]string, len(named))
	for i, f := range named {
		names[i] = f.String()
	}

	want := "service lacks " + strings.Join(names, ", ")
	if !errors.Is(err, remote.ErrInvalid) || s != nil || !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("Open = %v, %v; want nil and ErrInvalid ending %q", s, err, want)
	}

	if l := r.lines(t, "ERROR"); len(l) != 1 || l[0]["missing"] != strings.Join(names, ", ") {
		t.Errorf("Error lines %v, want one naming %q", l, strings.Join(names, ", "))
	}

	r.capabilities(t, append(named, absent...)...)
}

// On LocalStack with no setting, Open returns a store whose puts succeed, the
// claim absent, the health object stored and nothing left under check/; the
// check ran in the namespace its source drew, sent its one conditional request
// there, recorded every feature present and logged one Info line.
func TestOpenOnLocalStack(t *testing.T) {
	r := newOpenRig(t, s3fault.Emulator, nil)

	s, claim, err := r.open(t)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if claim.Body != nil || !errors.Is(claim.Err, remote.ErrNotFound) {
		t.Errorf("claim %+v, want no body and ErrNotFound", claim)
	}

	if b, ok := r.stored(t, r.ns+"control/health"); !ok || !bytes.Equal(b, healthBody) {
		t.Errorf("health object %q, held %v; want %q", b, ok, healthBody)
	}

	r.leftUnderCheck(t)

	body := randomBytes(openBlock)
	if err := s.Put(t.Context(), remote.Name{9}, bytes.NewReader(body), openBlock, crc32cOf(body)); err != nil {
		t.Errorf("Put of the largest block: %v", err)
	}

	for _, q := range r.tr.Requests() {
		if q.Op != "PutObject" || strings.HasPrefix(q.Key, r.ns+"control/") || q.Key == (&store{prefix: r.ns}).blockKey(remote.Name{9}) {
			continue
		}

		if !strings.HasPrefix(q.Key, r.checkNS) {
			t.Errorf("the check put %s, outside the namespace %s its source drew", q.Key, r.checkNS)
		}
	}

	if c := conditional(r.tr.Requests()); len(c) != 1 || !strings.HasPrefix(c[0].Key, r.checkNS) {
		t.Errorf("conditional requests %v, want one, under %s", named(c), r.checkNS)
	}

	r.capabilities(t)

	// Steps 1 to 7 in order: the first request is step 1's, the bucket's
	// settings are read once step 4's conditional put is sent, the claim then,
	// the health object after it, and the cleanup's batch last of the check.
	reqs := r.tr.Requests()
	at := func(op, key string) int {
		return slices.IndexFunc(reqs, func(q s3fault.Request) bool { return q.Op == op && strings.HasPrefix(q.Key, key) })
	}
	cleanupAt := -1
	for i, q := range reqs {
		if q.Op == "DeleteObjects" {
			cleanupAt = i
		}
	}

	order := []int{
		at("PutObject", r.checkNS+"integrity/"), slices.IndexFunc(reqs, func(q s3fault.Request) bool { return q.Header.Get("If-None-Match") != "" }),
		at("GetBucketVersioning", ""), at("GetBucketEncryption", ""),
		at("GetObject", r.ns+"control/claim"), at("PutObject", r.ns+"control/health"), cleanupAt,
	}
	if order[0] != 0 || !slices.IsSorted(order) || slices.Contains(order, -1) {
		t.Errorf("the check's steps reached the service at %v, want 0 first and every step after the one before", order)
	}

	info := r.lines(t, "INFO")
	if len(info) != 1 || info[0]["mechanism"] != "crc32c" || info[0]["rejection_code"] != "BadDigest" ||
		info[0]["storage_class"] != "STANDARD" || info[0]["batch_delete"] != true {
		t.Errorf("Info lines %v, want one with crc32c, BadDigest, STANDARD and batch_delete", info)
	}

	if l := r.lines(t, "ERROR"); len(l) != 0 {
		t.Errorf("Error lines %v, want none", l)
	}
}

// largePuts counts the requests that put the large proof's correct object,
// one per proof whatever the mechanism.
func largePuts(reqs []s3fault.Request) int {
	n := 0
	for _, q := range reqs {
		if q.Op == "PutObject" && strings.HasSuffix(q.Key, "/integrity/large") {
			n++
		}
	}

	return n
}

// Opens of several namespaces at once on one client prove put integrity once
// and each choose its mechanism; a proof that failed, or found integrity
// missing, is not kept, and another client, though on the same
// configuration, proves again.
func TestOpenProvesIntegrityOncePerClient(t *testing.T) {
	const opens = 4

	r := newOpenRig(t, s3fault.Emulator, nil)

	// The first proof fails at its large put: the seeded source draws its
	// check namespace, the one the rule names.
	r.tr.Inject(s3fault.Rule{Op: "PutObject", KeyPrefix: r.checkNS + "integrity/large", Times: 1},
		s3fault.Answer(http.StatusInternalServerError, "InternalError", nil))

	if _, _, err := r.open(t); !errors.Is(err, remote.ErrTransient) {
		t.Fatalf("Open with its large put failing = %v, want ErrTransient", err)
	}

	// The seeded source is spent; the opens after it draw at random, before
	// any of them runs, since the check reads its source unlocked.
	r.c.setCheckSources(nil, rand.Reader)

	// The second proof finds integrity missing at its large puts, both sent
	// with no checksum and so both stored.
	r.tr.Inject(s3fault.Rule{Op: "PutObject", KeyPrefix: r.ns, MinBody: openBlock / 2, Times: 2},
		s3fault.StripHeaders("X-Amz-Checksum-Crc32c", "X-Amz-Sdk-Checksum-Algorithm"))

	// A bound on the opens after the first, so one left waiting on a proof
	// slot nobody returned fails its assertion instead of hanging the run.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	if _, _, err := Open(ctx, r.c, r.ns, remote.Mutable); !errors.Is(err, remote.ErrInvalid) || !strings.Contains(err.Error(), featPutIntegrity.String()) {
		t.Fatalf("Open with its large puts unchecked = %v, want ErrInvalid naming %s", err, featPutIntegrity)
	}

	var wg sync.WaitGroup
	stores := make([]remote.Store, opens)
	errs := make([]error, opens)
	for i := range opens {
		ns := r.tg.Namespace(t)
		wg.Go(func() {
			stores[i], _, errs[i] = Open(ctx, r.c, ns, remote.Mutable)
		})
	}
	wg.Wait()

	for _, s := range stores {
		if s != nil {
			t.Cleanup(func() { _ = s.Close() })
		}
	}

	for i, err := range errs {
		if err != nil {
			t.Fatalf("Open %d of %d at once: %v", i+1, opens, err)
		}

		if got := stores[i].Checksum(); got != remote.ChecksumCRC32C {
			t.Errorf("Open %d of %d at once chose %v, want CRC32C", i+1, opens, got)
		}
	}

	if got := largePuts(r.tr.Requests()); got != 3 {
		t.Errorf("%d large proofs across a failed open, a refused one and %d at once, want 3", got, opens)
	}

	// Another client on the same target, under the same watch.
	cfg := r.config()
	cfg.MaxBlockSize = openBlock

	var otr *s3fault.Transport

	other, err := NewClient(cfg, r.deps(slog.New(slog.DiscardHandler), &calls{}, &otr, nil))
	if err != nil {
		t.Fatalf("NewClient of another client: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })

	s, _, err := Open(ctx, other, r.tg.Namespace(t), remote.Mutable)
	if err != nil {
		t.Fatalf("Open on another client: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if got := largePuts(otr.Requests()); got != 1 {
		t.Errorf("another client ran %d large proofs, want 1 of its own", got)
	}
}

// An open that takes a kept proof wrote nothing under its check namespace's
// integrity/ keys, so its cleanup sends no delete for them, and it still
// reports put integrity present; the open that proved does delete them.
// Batch delete is refused so each delete is a request naming its key.
func TestOpenOnAKeptProofDeletesNoProofKeys(t *testing.T) {
	r := newOpenRig(t, s3fault.Emulator, nil)
	r.tr.Inject(s3fault.Rule{Op: "DeleteObjects"}, s3fault.Answer(http.StatusNotImplemented, "NotImplemented", nil))

	proofDeletes := func(ns string) int {
		n := 0
		for _, q := range requestsOf(r.tr, "DeleteObject") {
			if strings.HasPrefix(q.Key, ns) && strings.Contains(q.Key, "/integrity/") {
				n++
			}
		}

		return n
	}

	if _, _, err := r.open(t); err != nil {
		t.Fatalf("Open that proves: %v", err)
	}

	r.leftUnderCheck(t)

	if got, want := proofDeletes(r.ns), len(checkKeys(r.checkNS, true))-len(checkKeys(r.checkNS, false)); got != want {
		t.Errorf("the open that proved sent %d deletes under integrity/, want %d, one per proof key", got, want)
	}

	r.c.setCheckSources(nil, rand.Reader) // the seeded source is spent

	ns := r.tg.Namespace(t)
	s, _, err := Open(t.Context(), r.c, ns, remote.Mutable)
	if err != nil {
		t.Fatalf("Open on the kept proof: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if got := proofDeletes(ns); got != 0 {
		t.Errorf("the open on the kept proof sent %d deletes under integrity/, want 0: it wrote none there", got)
	}

	if keys := r.rawKeys(t, ns+"check/"); len(keys) != 0 {
		t.Errorf("the open on the kept proof left %v under its check namespace, want nothing", keys)
	}

	if want := (capability{ns, featPutIntegrity.String(), true}); !slices.Contains(r.rec.capabilities(), want) {
		t.Errorf("the open on the kept proof recorded no %+v among %+v", want, r.rec.capabilities())
	}
}

// A one-zone class is reported with its failure domain.
func TestOpenReportsAOneZoneClass(t *testing.T) {
	r := newOpenRig(t, s3fault.Emulator, func(c *ClientConfig) { c.StorageClass = "ONEZONE_IA" })

	if _, _, err := r.open(t); err != nil {
		t.Fatalf("Open: %v", err)
	}

	info := r.lines(t, "INFO")
	if len(info) != 1 || info[0]["storage_class"] != "ONEZONE_IA" || info[0]["failure_domain"] != "one zone" {
		t.Errorf("Info lines %v, want one naming ONEZONE_IA and one zone", info)
	}
}

// expiring is a lifecycle rule expiring every object under prefix after a day.
func expiring(prefix string) types.LifecycleRule {
	return types.LifecycleRule{
		ID: aws.String("expire"), Status: types.ExpirationStatusEnabled,
		Filter:     &types.LifecycleRuleFilter{Prefix: aws.String(prefix)},
		Expiration: &types.LifecycleExpiration{Days: aws.Int32(1)},
	}
}

// kms sets the bucket's default encryption to a KMS key, under which an ETag
// is not the MD5 of the stored bytes.
func kms(t *testing.T, r *openRig) {
	t.Helper()

	_, err := r.tg.Admin.PutBucketEncryption(t.Context(), &s3.PutBucketEncryptionInput{
		Bucket: &r.tg.Bucket,
		ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{Rules: []types.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAwsKms},
		}}},
	})
	r.applied(t, "a KMS default encryption", err)
}

// applied fails t on err, the answer to setting what on the rig's bucket; on
// a production service it skips t instead when the answer says the service
// does not support the setting, naming the service and the setting.
//
// decision: a setting a production service does not support skips its row,
// the refusal named in the skip, rather than failing it: the row cannot run
// on a bucket that does not hold its setting, and passing it would claim a
// verdict nobody reached. The same row runs on LocalStack, which holds every
// setting these rows apply, so the row still runs in a tier. Any other
// error, a throttle, a 5xx or a denial, fails it. This skip does not see a
// service that accepts a setting and ignores it. The real-bucket rows read
// their setting back or measure it, and skip when the bucket does not hold
// it; the versioning and lifecycle rows here do not, and fail on such a
// service.
func (r *openRig) applied(t *testing.T, what string, err error) {
	t.Helper()

	switch {
	case err == nil:
	case r.tg.Production() && refused(r.tg.Service, err):
		t.Skipf("%s does not support %s: %v", r.tg.Service, what, err)
	default:
		t.Fatalf("setting %s on %s: %v", what, r.tg.Service, err)
	}
}

// Each bucket setting set for real, on a bucket of the row's own, refuses the
// open naming its feature, two at once both; settings that cannot reach the
// prefix open, and so does a KMS default under the CRC32C LocalStack's check
// chooses.
func TestOpenJudgesEachBucketSetting(t *testing.T) {
	versioning := func(st types.BucketVersioningStatus) func(*testing.T, *openRig) {
		return func(t *testing.T, r *openRig) {
			_, err := r.tg.Admin.PutBucketVersioning(t.Context(), &s3.PutBucketVersioningInput{
				Bucket: &r.tg.Bucket, VersioningConfiguration: &types.VersioningConfiguration{Status: st},
			})
			r.applied(t, "versioning "+string(st), err)
		}
	}

	lifecycle := func(rules func(ns string) []types.LifecycleRule) func(*testing.T, *openRig) {
		return func(t *testing.T, r *openRig) {
			_, err := r.tg.Admin.PutBucketLifecycleConfiguration(t.Context(), &s3.PutBucketLifecycleConfigurationInput{
				Bucket: &r.tg.Bucket, LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: rules(r.ns)},
			})
			r.applied(t, "a lifecycle rule", err)
		}
	}

	expiringOn := func(ns string) []types.LifecycleRule { return []types.LifecycleRule{expiring(ns)} }

	tiering := func(t *testing.T, r *openRig) {
		_, err := r.tg.Admin.PutBucketIntelligentTieringConfiguration(t.Context(), &s3.PutBucketIntelligentTieringConfigurationInput{
			Bucket: &r.tg.Bucket, Id: aws.String("archive"),
			IntelligentTieringConfiguration: &types.IntelligentTieringConfiguration{
				Id: aws.String("archive"), Status: types.IntelligentTieringStatusEnabled,
				Tierings: []types.Tiering{{AccessTier: types.IntelligentTieringAccessTierArchiveAccess, Days: aws.Int32(90)}},
			},
		})
		r.applied(t, "an archive tiering configuration", err)
	}

	transition := func(string) []types.LifecycleRule {
		return []types.LifecycleRule{{
			ID: aws.String("archive"), Status: types.ExpirationStatusEnabled,
			Filter: &types.LifecycleRuleFilter{Prefix: aws.String("")},
			// 90 days, Scaleway's least for a GLACIER transition, which it
			// refuses below that as a malformed rule.
			Transitions: []types.Transition{{Days: aws.Int32(90), StorageClass: types.TransitionStorageClassGlacier}},
		}}
	}

	for _, tc := range []struct {
		name string
		// target is the row's: a bucket of its own on the service, but for a
		// verdict that follows the mechanism LocalStack's check chooses, and
		// the archive tier, whose row on a production service reads it back
		// first
		target  targetOf
		set     []func(*testing.T, *openRig)
		missing []feature
	}{
		{"versioning_enabled", freshService, []func(*testing.T, *openRig){versioning(types.BucketVersioningStatusEnabled)}, []feature{featVersioning}},
		{"versioning_suspended", freshService, []func(*testing.T, *openRig){
			versioning(types.BucketVersioningStatusEnabled), versioning(types.BucketVersioningStatusSuspended),
		}, []feature{featVersioning}},
		{"expiring_on_the_prefix", freshService, []func(*testing.T, *openRig){lifecycle(expiringOn)}, []feature{featLifecycle}},
		{"transition_on_every_key", freshService, []func(*testing.T, *openRig){lifecycle(transition)}, []feature{featLifecycle}},
		{"archive_tiering", s3fault.Emulator, []func(*testing.T, *openRig){tiering}, []feature{featTiering}},
		{"versioning_and_expiring", freshService, []func(*testing.T, *openRig){
			versioning(types.BucketVersioningStatusEnabled), lifecycle(expiringOn),
		}, []feature{featVersioning, featLifecycle}},
		{"expiring_on_another_prefix", freshService, []func(*testing.T, *openRig){
			lifecycle(func(string) []types.LifecycleRule { return expiringOn("other/") }),
		}, nil},
		{"kms_under_crc32c", s3fault.Emulator, []func(*testing.T, *openRig){kms}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOpenRig(t, tc.target, nil)
			for _, set := range tc.set {
				set(t, r)
			}

			s, _, err := r.open(t)
			r.leftUnderCheck(t)

			if tc.missing == nil {
				if err != nil {
					t.Fatalf("Open: %v, want it to open", err)
				}

				r.capabilities(t)

				return
			}

			r.refused(t, s, err, tc.missing)

			if _, ok := r.stored(t, r.ns+"control/health"); ok {
				t.Error("a refused open put the health object")
			}
		})
	}
}

// For each bucket-setting read, 403 refuses naming its feature, 501, 405
// NotImplemented and a 404 with the setting's not-found code pass, and a 503
// fails the open ErrTransient after exactly one request of it, its error
// naming the read.
func TestOpenReadsEachSettingsReply(t *testing.T) {
	for _, read := range []struct {
		op string
		f  feature
	}{
		{"GetBucketVersioning", featVersioning},
		{"GetBucketLifecycleConfiguration", featLifecycle},
		{"ListBucketIntelligentTieringConfigurations", featTiering},
		{"GetBucketEncryption", featEncryption},
	} {
		for _, tc := range []struct {
			status int
			code   string
		}{{403, "AccessDenied"}, {501, "NotImplemented"}, {405, "NotImplemented"}, {404, settingNotFound[read.f]}, {503, "ServiceUnavailable"}} {
			if tc.status == 404 && tc.code == "" {
				continue // versioning has no not-found code: S3 answers no status
			}

			t.Run(fmt.Sprintf("%s_%d", read.op, tc.status), func(t *testing.T) {
				r := newOpenRig(t, s3fault.Service, nil)
				r.tr.Inject(s3fault.Rule{Op: read.op}, s3fault.Answer(tc.status, tc.code, nil))

				s, _, err := r.open(t)
				r.leftUnderCheck(t)

				switch tc.status {
				case 403:
					r.refused(t, s, err, []feature{read.f})
				case 501, 405, 404:
					if err != nil {
						t.Fatalf("Open: %v, want a %d %s to pass", err, tc.status, tc.code)
					}

					r.capabilities(t)
				case 503:
					if !errors.Is(err, remote.ErrTransient) || s != nil {
						t.Errorf("Open = %v, %v; want nil and ErrTransient", s, err)
					}

					if want := "reading the bucket's " + read.f.String(); err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("Open's error %v does not name the read, want it to contain %q", err, want)
					}

					if n := len(requestsOf(r.tr, read.op)); n != 1 {
						t.Errorf("%d %s requests, want exactly one", n, read.op)
					}

					if got := r.rec.capabilities(); len(got) != 0 {
						t.Errorf("a failed check recorded %+v, want nothing", got)
					}
				}
			})
		}
	}
}

// A stored claim comes back whole; one that cannot be read opens with its
// error.
func TestOpenHandsBackTheClaim(t *testing.T) {
	t.Run("stored", func(t *testing.T) {
		r := newOpenRig(t, s3fault.Service, nil)
		// Under its CRC32C, as PutControl stores it: a control get refuses a
		// reply no checksum covers.
		if _, err := r.tg.Admin.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &r.tg.Bucket, Key: aws.String(r.ns + "control/claim"),
			Body: strings.NewReader("the claim"), ChecksumCRC32C: aws.String(base64.StdEncoding.EncodeToString(crc32cOf([]byte("the claim"))))}); err != nil {
			t.Fatalf("PutObject the claim: %v", err)
		}

		_, claim, err := r.open(t)
		if err != nil || claim.Err != nil || string(claim.Body) != "the claim" {
			t.Errorf("Open = %+v, %v; want the claim's body and no error", claim, err)
		}
	})

	t.Run("unreadable", func(t *testing.T) {
		r := newOpenRig(t, s3fault.Service, nil)
		r.tr.Inject(s3fault.Rule{Op: "GetObject", KeyPrefix: r.ns + "control/claim"}, s3fault.Answer(503, "ServiceUnavailable", nil))

		s, claim, err := r.open(t)
		if err != nil || s == nil || claim.Body != nil || !errors.Is(claim.Err, remote.ErrTransient) {
			t.Errorf("Open = %v, %+v, %v; want a store and Claim.Err ErrTransient", s, claim, err)
		}
	})
}

// A cleanup that fails, with batch delete unsupported and every one-key delete
// under the check namespace failing, opens anyway and logs one Warn line.
func TestOpenSurvivesAFailedCleanup(t *testing.T) {
	r := newOpenRig(t, s3fault.Service, nil)
	r.tr.Inject(s3fault.Rule{Op: "DeleteObjects"}, s3fault.Answer(501, "NotImplemented", nil))
	r.tr.Inject(s3fault.Rule{Op: "DeleteObject", KeyPrefix: r.checkNS}, s3fault.Answer(500, "InternalError", nil))

	if _, _, err := r.open(t); err != nil {
		t.Fatalf("Open: %v, want a failed cleanup not to fail it", err)
	}

	if w := r.lines(t, "WARN"); len(w) != 1 || w[0]["left"] != float64(len(checkKeys(r.checkNS, true))) {
		t.Errorf("Warn lines %v, want one with left %d", w, len(checkKeys(r.checkNS, true)))
	}

	if n := len(requestsOf(r.tr, "DeleteObject")); n != 1 {
		t.Errorf("%d DeleteObject requests, want the cleanup to stop at the first failure", n)
	}

	r.capabilities(t, featBatchDelete)

	// The keys left show the size step 1 proved its mechanism at: the larger
	// of the client's largest block, the bound Put enforces, and a control
	// object's bound, here the block.
	if b, ok := r.stored(t, r.checkNS+"integrity/large"); !ok || len(b) != openBlock {
		t.Errorf("the largest-block proof stored %d bytes, held %v; want %d, the client's largest block", len(b), ok, openBlock)
	}
}

// A cleanup whose batch fails logs every key left, and the open stands.
func TestCleanupOfAFailedBatch(t *testing.T) {
	r := newOpenRig(t, s3fault.Service, nil)
	r.tr.Inject(s3fault.Rule{Op: "DeleteObjects"}, s3fault.Answer(500, "InternalError", nil))

	cleanup(t.Context(), r.c, r.ns, r.checkNS, true, true)

	if w := r.lines(t, "WARN"); len(w) != 1 || w[0]["left"] != float64(len(checkKeys(r.checkNS, true))) {
		t.Errorf("Warn lines %v, want one with left %d", w, len(checkKeys(r.checkNS, true)))
	}
}

// An open cancelled while step 4 waits on a lagging listing still deletes
// everything the check wrote.
func TestOpenCancelledCleansUp(t *testing.T) {
	r := newOpenRig(t, s3fault.Service, nil)
	r.tr.Inject(s3fault.Rule{}, s3fault.HoldNewKeys(relists+1))

	clk := sim.NewTestClock(time.Unix(0, 0))
	r.c.setCheckSources(clk, nil)
	armed := clk.Armed(relistWait)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, _, err := Open(ctx, r.c, r.ns, remote.Mutable)
		done <- err
	}()

	select {
	case <-armed:
		cancel()
	case err := <-done:
		t.Fatalf("Open returned %v before step 4 waited", err)
	case <-time.After(2 * time.Minute): // a backstop only; the wait is seen on the clock
		t.Fatal("step 4 never waited on the clock")
	}

	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Open = %v, want context.Canceled", err)
	}

	r.leftUnderCheck(t)
}

// A step 1 that proves nothing leaves steps 2 to 4 unverified and unnamed,
// while step 5 still runs: a refused encryption read is named beside it.
// CRC32C, proved small, is broken at the largest object, so nothing is proved.
func TestOpenWithNothingProved(t *testing.T) {
	r := newOpenRig(t, s3fault.Emulator, nil)
	r.tr.Inject(s3fault.Rule{Op: "PutObject", MinBody: openBlock / 2}, s3fault.StripHeaders("X-Amz-Checksum-Crc32c", "X-Amz-Sdk-Checksum-Algorithm"))
	r.tr.Inject(s3fault.Rule{Op: "GetBucketEncryption"}, s3fault.Answer(403, "AccessDenied", nil))

	s, _, err := r.open(t)
	r.refused(t, s, err, []feature{featPutIntegrity, featEncryption}, probeFeatures...)
	r.leftUnderCheck(t)
}

// Under Cubbit DS3's composition the check chooses the ETag and opens, with
// conditional_put 0; the same service under a KMS default encryption, set for
// real, refuses naming encryption.
func TestOpenUnderCubbitDS3(t *testing.T) {
	t.Run("opens_with_the_etag", func(t *testing.T) {
		r := newOpenRig(t, s3fault.Emulator, nil)
		cubbit(r.tr)

		s, _, err := r.open(t)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		if got := s.(*store).Checksum(); got != remote.ChecksumNone {
			t.Errorf("Checksum %v, want ChecksumNone, the ETag", got)
		}

		r.capabilities(t, featConditionalPut)
		r.leftUnderCheck(t)
	})

	t.Run("refused_under_kms", func(t *testing.T) {
		r := newOpenRig(t, s3fault.Emulator, nil)
		kms(t, r)
		cubbit(r.tr)

		s, _, err := r.open(t)
		r.refused(t, s, err, []feature{featEncryption}, featConditionalPut)
	})
}

// A wrong secret, which LocalStack does not check, scripted as S3 answers it
// to every request: the open fails ErrDenied of cause access, and neither its
// error nor any log record, the failed cleanup's among them, holds the access
// key, the secret or the signature.
func TestOpenRefusesAWrongSecret(t *testing.T) {
	const key, secret, signature = "AKIDOPENCHECKKEY", "the-wrong-secret-value", "5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7"

	r := newOpenRig(t, s3fault.Service, func(c *ClientConfig) { c.AccessKeyID, c.SecretAccessKey = key, secret })

	body := []byte(`<?xml version="1.0" encoding="UTF-8"?>` +
		`<Error><Code>SignatureDoesNotMatch</Code><Message>The request signature we calculated does not match the signature you provided.</Message>` +
		`<AWSAccessKeyId>` + key + `</AWSAccessKeyId><SignatureProvided>` + signature + `</SignatureProvided>` +
		`<RequestId>s3fault</RequestId></Error>`)
	r.tr.Inject(s3fault.Rule{}, s3fault.Answer(403, "SignatureDoesNotMatch", body))

	s, _, err := r.open(t)

	var d *remote.DeniedError
	if s != nil || !errors.As(err, &d) || d.Cause != remote.CauseAccess {
		t.Fatalf("Open = %v, %v; want nil and ErrDenied of cause access", s, err)
	}

	r.log.mu.Lock()
	logged := r.log.buf.String()
	r.log.mu.Unlock()

	if logged == "" {
		t.Fatal("the refused open logged nothing, want the cleanup's Warn line to search")
	}

	for _, leak := range []string{key, secret, signature} {
		if strings.Contains(err.Error(), leak) || strings.Contains(logged, leak) {
			t.Errorf("%q appears in the error %q or the log %q", leak, err, logged)
		}
	}
}

// A client whose largest block is below a control object's bound checks at
// that bound: a lifecycle rule expiring only objects larger than the block
// still reaches the keys object and refuses the open, and step 1 proves its
// mechanism at the bound.
func TestOpenChecksAtTheControlBound(t *testing.T) {
	const block = 1 << 10

	small := func(cfg *ClientConfig) { cfg.MaxBlockSize = block }

	t.Run("lifecycle", func(t *testing.T) {
		r := newOpenRig(t, freshService, small)

		rule := expiring(r.ns)
		rule.Filter = &types.LifecycleRuleFilter{And: &types.LifecycleRuleAndOperator{
			Prefix: aws.String(r.ns), ObjectSizeGreaterThan: aws.Int64(64 << 10),
		}}
		_, err := r.tg.Admin.PutBucketLifecycleConfiguration(t.Context(), &s3.PutBucketLifecycleConfigurationInput{
			Bucket: &r.tg.Bucket, LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{rule}},
		})
		r.applied(t, "a lifecycle rule above 64 KiB", err)

		s, _, err := r.open(t)
		r.refused(t, s, err, []feature{featLifecycle})
	})

	t.Run("integrity", func(t *testing.T) {
		r := newOpenRig(t, s3fault.Service, small)
		r.tr.Inject(s3fault.Rule{Op: "DeleteObjects"}, s3fault.Answer(501, "NotImplemented", nil))
		r.tr.Inject(s3fault.Rule{Op: "DeleteObject", KeyPrefix: r.checkNS}, s3fault.Answer(500, "InternalError", nil))

		if _, _, err := r.open(t); err != nil {
			t.Fatalf("Open: %v", err)
		}

		if b, ok := r.stored(t, r.checkNS+"integrity/large"); !ok || len(b) != remote.MaxControl {
			t.Errorf("the largest-object proof stored %d bytes, held %v; want %d, the control bound over a %d-byte block", len(b), ok, remote.MaxControl, block)
		}
	})
}
