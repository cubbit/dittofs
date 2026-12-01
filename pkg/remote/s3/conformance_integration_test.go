//go:build integration

package s3

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/remotetest"
	"github.com/cubbit/dittofs/pkg/remote/s3/s3fault"
)

// The S3 store passes the conformance suite against the row's target, opened
// through the checked Open as the node opens it, deleting in batches and,
// with the batch refused as unsupported so the check records none, one name
// per request, each row over a fresh namespace of a fresh target; and every
// request of the run is signed with an unsigned payload and carries no
// conditional header but the one each open's check sends into its check
// namespace (RFC 4 Appendix C.3, §4.3).
//
// The subject backs PutRaw, Reopen, Raw and ReadOnly, which refuses every
// PutObject under the prefix with 403 AccessDenied on the client's transport,
// so on every store over the client, Reopen's included. Load is left unset,
// so its rows skip: they need a record of every call the store took, which
// only the in-memory store keeps.
func TestConformance(t *testing.T) {
	// The service's first connection, before any row's watch, for the reason
	// watch gives.
	if productionRun() {
		s3fault.Service(t)
	} else {
		s3fault.LocalStack(t)
	}

	for _, mode := range []struct {
		name  string
		batch bool
	}{{"batch", true}, {"one_name", false}} {
		t.Run(mode.name, func(t *testing.T) {
			// Run's rows run one after another, so the opener appends unlocked.
			var (
				trs   []*s3fault.Transport
				opens int
			)

			remotetest.Run(t, func(t *testing.T) remotetest.Subject {
				r := &rig{tg: s3fault.Service(t)}

				var tr *s3fault.Transport

				cfg := r.config()
				cfg.MaxBlockSize = openBlock

				c, err := NewClient(cfg, r.deps(slog.New(slog.DiscardHandler), &calls{}, &tr, nil))
				if err != nil {
					t.Fatalf("NewClient: %v", err)
				}
				t.Cleanup(func() { _ = c.Close() })
				trs = append(trs, tr)

				if !mode.batch {
					tr.Inject(s3fault.Rule{Op: "DeleteObjects"}, s3fault.Answer(http.StatusNotImplemented, "NotImplemented", nil))
				}

				// The store's prefix sits one level under the namespace, so a key
				// it wrote beside its prefix is still the namespace's, and seen.
				ns := r.tg.Namespace(t)
				prefix := ns + "store/"

				// The bucket is the row's own on LocalStack, so every key of it
				// is listed; a production bucket holds others' keys beside the
				// namespace.
				listed := ""
				if r.tg.Production() {
					listed = ns
				}

				// writable removes the read-only refusal; nil while there is none.
				var writable func()

				opens++
				checked, _, err := Open(t.Context(), c, prefix, remote.Mutable)
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				t.Cleanup(func() { _ = checked.Close() })

				s := checked.(*store)
				if s.choice.batch != mode.batch {
					t.Fatalf("the check chose batch delete %v, want %v", s.choice.batch, mode.batch)
				}
				if !r.tg.Production() && s.choice.sum != remote.ChecksumCRC32C {
					t.Fatalf("the check chose %v, want CRC32C, the one LocalStack enforces", s.choice.sum)
				}

				return remotetest.Subject{
					Store: s,
					PutRaw: func(ctx context.Context, key string, body []byte) error {
						_, err := r.tg.Admin.PutObject(ctx, &s3.PutObjectInput{Bucket: &r.tg.Bucket, Key: new(prefix + key), Body: strings.NewReader(string(body))})
						return err
					},
					// Over what the check proved, not a second check: the suite's
					// Control row reads the health object it put back through the
					// reopened store, which a check would have put again.
					Reopen: func(context.Context) (remote.Store, error) { return open(c, prefix, remote.Mutable, s.choice) },
					Raw:    func(ctx context.Context) ([]string, error) { return rawUnder(ctx, r, listed, prefix) },
					ReadOnly: func(_ context.Context, on bool) error {
						switch {
						case on && writable == nil:
							writable = tr.Inject(s3fault.Rule{Op: "PutObject", KeyPrefix: prefix}, s3fault.Answer(http.StatusForbidden, "AccessDenied", nil))
						case !on && writable != nil:
							writable()
							writable = nil
						}

						return nil
					},
				}
			})

			checkSigned(t, trs, opens)
		})
	}
}

// rawUnder lists every key of r's bucket under listed relative to prefix,
// and fails on a key outside it: what is listed is the row's own, so the store
// wrote it.
func rawUnder(ctx context.Context, r *rig, listed, prefix string) ([]string, error) {
	var keys []string

	pages := s3.NewListObjectsV2Paginator(r.tg.Admin, &s3.ListObjectsV2Input{Bucket: &r.tg.Bucket, Prefix: &listed})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		for _, o := range page.Contents {
			k, ok := strings.CutPrefix(*o.Key, prefix)
			if !ok {
				return nil, fmt.Errorf("the bucket holds %q, outside the store's prefix %q", *o.Key, prefix)
			}

			keys = append(keys, k)
		}
	}

	return keys, nil
}

// checkSigned fails t on the first request the transports saw that was not
// signed with SigV4 over x-amz-content-sha256 UNSIGNED-PAYLOAD, or that
// carried a conditional header, but for one PutObject into a check namespace
// per open, and when they saw none.
func checkSigned(t *testing.T, trs []*s3fault.Transport, opens int) {
	t.Helper()

	seen, bad, checks := 0, 0, 0

	for _, tr := range trs {
		for _, req := range tr.Requests() {
			seen++

			if req.Op == "PutObject" && strings.Contains(req.Key, "/check/") && req.Header.Get("If-None-Match") == "*" {
				checks++
				req.Header.Del("If-None-Match")
			}

			if why := unsigned(req.Header); why != "" {
				if bad++; bad == 1 {
					t.Errorf("%s of %q %s, want it signed over x-amz-content-sha256 UNSIGNED-PAYLOAD and no conditional header", req.Op, req.Key, why)
				}
			}
		}
	}

	if bad > 1 {
		t.Errorf("%d of %d requests were wrongly signed or conditional, the first listed", bad, seen)
	}

	if seen == 0 {
		t.Error("the transports saw no request, want every request of the run")
	}

	if checks != opens {
		t.Errorf("%d conditional puts into a check namespace over %d opens, want one per open", checks, opens)
	}
}

// unsigned says what is wrong with h's signing, "" when nothing is.
func unsigned(h http.Header) string {
	if v := h.Values("X-Amz-Content-Sha256"); len(v) != 1 || v[0] != "UNSIGNED-PAYLOAD" {
		return "carried x-amz-content-sha256 " + strings.Join(v, ",")
	}

	// Only the algorithm and the signed headers are named: the Authorization
	// holds the access key and the signature, which no output may.
	auth := h.Get("Authorization")
	algorithm, _, _ := strings.Cut(auth, " ")
	_, signed, _ := strings.Cut(auth, "SignedHeaders=")
	signed, _, _ = strings.Cut(signed, ",")

	if algorithm != "AWS4-HMAC-SHA256" || !strings.Contains(";"+signed+";", ";x-amz-content-sha256;") {
		return "carried an Authorization of algorithm " + algorithm + " over the signed headers " + signed
	}

	for k := range h {
		if strings.HasPrefix(k, "If-") || strings.HasPrefix(k, "X-Amz-If-") || strings.HasPrefix(k, "X-Amz-Copy-Source-If-") {
			return "carried the conditional header " + k
		}
	}

	return ""
}
