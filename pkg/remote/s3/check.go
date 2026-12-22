package s3

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/cubbit/dittofs/pkg/remote"
)

// healthBody is the health object's body; nothing reads its content on a
// namespace's store.
var healthBody = []byte("dittofs health\n")

// refusedError is an open the capability check refused: it names, in check
// order, every missing feature whose absence refuses the open.
type refusedError struct{ missing string }

func (e *refusedError) Error() string {
	return "remote/s3: open refused: service lacks " + e.missing
}

func (e *refusedError) Unwrap() error { return remote.ErrInvalid }

// cleanupTimeout bounds the check's cleanup, which runs on after the open's
// own context has ended so a cancelled open still deletes what it wrote.
const cleanupTimeout = 30 * time.Second

// check is the capability check of s, the namespace's store (RFC 4 Appendix
// C.4), steps 1 to 7 in order, in a fresh check namespace drawn from the
// client's random source. It sets s.choice to what step 1 and step 3 proved
// and returns the claim step 6 read and the verdict. Steps 2 to 4 run only
// once step 1 proved a mechanism, and their features stay unverified
// otherwise; steps 5 and 6 run whatever step 1 found, so a refusal names every
// missing feature it can. Step 7 puts the health object only when nothing
// refuses the open. A call that fails rather than answers fails the check with
// its error as the table maps it. Whatever the outcome, every key the check
// namespace may hold is deleted after, a failure logged and not returned.
//
// decision: a store's open calls the service directly, outside the syncer.
// Its calls are a fixed handful per open, not per backup or per block, and a
// failure fails the open rather than any transfer, so no retry budget,
// throttle limit or health count is at stake. For the same reason the calls
// it makes to the SDK directly (steps 1 to 3 and 5, and the cleanup) are not
// counted in the store's request and byte metrics; those it makes through the
// store's own calls (step 4's lists, the claim read, the health put) are.
// Route them through a flow, and count them all, if opens become frequent
// enough, a periodic re-read reopening per pass say, that their requests
// show in a service's throttling or skew the metrics.
func check(ctx context.Context, s *store) (Claim, verdict, error) {
	c := s.c

	var id [8]byte
	if _, err := io.ReadFull(c.rand, id[:]); err != nil {
		return Claim{}, verdict{}, fmt.Errorf("remote/s3: drawing the check namespace: %w", err)
	}

	ns := s.prefix + "check/" + hex.EncodeToString(id[:]) + "/"

	var proof bool // step 1 ran here, so its keys may be under ns

	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()

		cleanup(cctx, c, s.prefix, ns, s.choice.batch, proof)
	}()

	largest := c.largest()

	ch, v, proof, err := provedIntegrity(ctx, c, ns)
	if err != nil {
		return Claim{}, verdict{}, err
	}

	if ch.proved {
		var w verdict
		ch, w, err = probe(ctx, c, ns, ch)
		s.choice = ch // a failed probe proves nothing: the cleanup deletes one key at a time

		if err != nil {
			return Claim{}, verdict{}, err
		}

		v.merge(w)
	}

	// decision: step 5 reads versioning after steps 1 to 4 have written, in
	// Appendix C.4's order, and the cleanup deletes carry no version ID; so on
	// a versioned bucket an open leaves noncurrent versions of the check's
	// keys, which a mutable store never deletes: steps 2 to 4's small ones on
	// every open, and step 1's, at most two of them as large as the largest
	// object, the put limit, about 65 MiB at the defaults, only on an open
	// that runs the proof.
	// Read versioning before step 1 if refused opens on versioned buckets
	// turn out to repeat.
	if err := judgeSettings(ctx, c, s.prefix, ch, largest, &v); err != nil {
		return Claim{}, verdict{}, err
	}

	var claim Claim
	claim.Body, _, claim.Err = s.GetControl(ctx, remote.RoleClaim)

	if v.refusals() == "" {
		if err := s.PutControl(ctx, remote.RoleHealth, healthBody); err != nil {
			return Claim{}, verdict{}, err
		}
	}

	return claim, v, nil
}

// merge takes every feature w verified.
func (v *verdict) merge(w verdict) {
	for f, st := range w {
		if st != stateUnverified {
			v[f] = st
		}
	}
}

// judgeSettings is step 5: the bucket's versioning status, lifecycle rules,
// tiering configurations, every page of them, and default encryption, each
// read as settingRead says and judged for the store under prefix, whose
// largest object is largest bytes. The
// encryption is judged only once step 1 proved a mechanism, since the ETag
// is what it can break.
func judgeSettings(ctx context.Context, c *Client, prefix string, ch choice, largest int64, v *verdict) error {
	b := &c.cfg.Bucket

	ver, err := c.api.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: b})
	if err := setting(ctx, v, featVersioning, err, func() bool { return judgeVersioning(ver.Status) }); err != nil {
		return err
	}

	lc, err := c.api.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: b})
	if err := setting(ctx, v, featLifecycle, err, func() bool {
		return judgeLifecycle(lc.Rules, prefix, largest)
	}); err != nil {
		return err
	}

	configs, err := tieringConfigs(ctx, c)
	if err := setting(ctx, v, featTiering, err, func() bool { return judgeTiering(configs, prefix) }); err != nil {
		return err
	}

	enc, err := c.api.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: b})

	judge := func() bool { return judgeEncryption(enc.ServerSideEncryptionConfiguration, ch.sum) }
	if !ch.proved {
		judge = nil // the ETag is what a default can break, and none is proved
	}

	return setting(ctx, v, featEncryption, err, judge)
}

// setting judges f from its read's error, and from judge when the read
// answered a configuration; a nil judge leaves f unverified unless the read
// was refused. A read that failed, or a failedRead, is returned as the table maps it, a 404 the
// table reads as an absent object read as the invalid reply it is.
func setting(ctx context.Context, v *verdict, f feature, err error, judge func() bool) error {
	out := settingRead(f, err)
	if fr, ok := errors.AsType[*failedRead](err); ok {
		err, out = fr.err, settingFailed
	}

	switch {
	case out == settingFailed:
		e := fromSDK(ctx, opSetting, recorded{}, nil, err)
		if errors.Is(e, remote.ErrNotFound) {
			e = wrap(opSetting, http.StatusNotFound, "NoSuchKey", remote.ErrInvalid)
		}

		// The read is named, since the step reads four settings and an
		// answer alone does not say which one it was.
		return fmt.Errorf("reading the bucket's %s: %w", f, e)
	case out == settingRefused:
		v.judge(f, false)
	case judge == nil:
	case out == settingNone:
		v.judge(f, true)
	default:
		v.judge(f, judge())
	}

	return nil
}

// tieringPages bounds the pages of tiering configurations the check reads: a
// bucket holds at most 1,000, so a service still truncating past it is
// failing.
const tieringPages = 100

// tieringConfigs lists every tiering configuration of the bucket, page by
// page, to the first page that is not truncated. The first page's error is
// returned as the SDK gave it, for settingRead to judge; a later page's error,
// a truncated page naming no new token, and a listing still truncated past
// tieringPages fail the read, since a configuration on a page not read could
// archive what the store writes, and "no configuration" means something only
// on the first request.
func tieringConfigs(ctx context.Context, c *Client) ([]types.IntelligentTieringConfiguration, error) {
	var (
		all   []types.IntelligentTieringConfiguration
		token *string
	)

	for page := range tieringPages {
		out, err := c.api.ListBucketIntelligentTieringConfigurations(ctx, &s3.ListBucketIntelligentTieringConfigurationsInput{
			Bucket: &c.cfg.Bucket, ContinuationToken: token,
		})
		if err != nil && page == 0 {
			return nil, err
		}

		if err != nil {
			return nil, &failedRead{err}
		}

		all = append(all, out.IntelligentTieringConfigurationList...)

		if !aws.ToBool(out.IsTruncated) {
			return all, nil
		}

		next := aws.ToString(out.NextContinuationToken)
		if next == "" || next == aws.ToString(token) {
			return nil, &failedRead{fmt.Errorf("remote/s3: %s: tiering page %d truncated with no new token: %w", opSetting, page+1, remote.ErrTransient)}
		}

		token = &next
	}

	return nil, &failedRead{fmt.Errorf("remote/s3: %s: tiering configurations still truncated after %d pages: %w", opSetting, tieringPages, remote.ErrTransient)}
}

// failedRead is a setting read that failed past its first reply, so setting
// maps err as a failed read whatever its status, never as an answer.
type failedRead struct{ err error }

func (e *failedRead) Error() string { return e.err.Error() }

func (e *failedRead) Unwrap() error { return e.err }

// checkKeys are the keys steps 2 to 4 may write under ns, and step 1's too
// when proof says it ran there, as integrity.go and probe.go name them, block
// keys and others, which the store's Delete of names cannot reach. The open's
// tests list the check namespace after it, so a key a step adds and this list
// misses shows there.
func checkKeys(ns string, proof bool) []string {
	s := &store{prefix: ns}
	keys := []string{ns + "read/object", ns + "delete/a", ns + "delete/b"}

	if proof {
		keys = append(keys,
			ns+"integrity/crc32c", ns+"integrity/crc32c-wrong",
			ns+"integrity/md5", ns+"integrity/md5-wrong",
			ns+"integrity/etag",
			ns+"integrity/large", ns+"integrity/large-wrong")
	}

	for _, n := range []remote.Name{{1}, {2}, {3}} {
		keys = append(keys, s.blockKey(n))
	}

	return keys
}

// cleanup deletes every key of checkKeys(ns, proof), in one batch where step 3
// proved one, else one key per request, stopping at the first failure so a
// service that is down costs one more request, not one per key. How many keys
// it could not delete is logged at Warn, with the check namespace, and not
// returned: nothing else deletes under it.
func cleanup(ctx context.Context, c *Client, prefix, ns string, batch, proof bool) {
	keys := checkKeys(ns, proof)
	left := len(keys)

	if batch {
		objs := make([]types.ObjectIdentifier, len(keys))
		for i := range keys {
			objs[i] = types.ObjectIdentifier{Key: &keys[i]}
		}

		out, err := c.api.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: &c.cfg.Bucket,
			Delete: &types.Delete{Objects: objs, Quiet: aws.Bool(false)},
		}, contentMD5)
		if err == nil {
			left = 0
			for _, e := range deleteResults(keys, out.Deleted, out.Errors) {
				if e != nil {
					left++
				}
			}
		}
	} else {
		for _, k := range keys {
			_, err := c.api.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &c.cfg.Bucket, Key: &k})
			if fromSDK(ctx, opDelete, recorded{}, nil, err) != nil {
				break
			}

			left--
		}
	}

	if left > 0 {
		c.log.Warn("remote capability check left keys behind", "prefix", prefix, "namespace", ns, "left", left)
	}
}
