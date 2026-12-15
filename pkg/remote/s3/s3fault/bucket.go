package s3fault

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// Bucket is a fresh bucket for one test; Admin is its target's Admin, which
// reaches it without the transport, to apply the bucket's settings for real
// and to read back what the service stored.
type Bucket struct {
	Name  string
	Admin *s3.Client
}

// FreshBucket creates a bucket of its own on the target it is given, named
// dittofs-test-<random> since a production service's names are global, with
// only the service's defaults (on LocalStack, SSE-S3 default encryption
// among them), and at cleanup removes it as Remove does: its multipart
// uploads, every version and delete marker, then the bucket; a cleanup that
// fails is an error naming the bucket, so a leak is seen.
func FreshBucket(tb testing.TB, t Target) *Bucket {
	tb.Helper()
	// rand.Text is base32, so lowered it is a valid bucket name.
	return createBucket(tb, t, testPrefix+strings.ToLower(rand.Text()))
}

// createBucket creates the bucket name on t, removed at cleanup. The removal
// is registered before the create, which may have made the bucket though it
// failed, as one whose reply was lost; remove takes a bucket that is missing.
// A create answered BucketAlreadyOwnedByYou made it: that is a retry's answer
// once an earlier attempt's reply was lost.
func createBucket(tb testing.TB, t Target, name string) *Bucket {
	tb.Helper()
	b := &Bucket{Name: name, Admin: t.Admin}
	tb.Cleanup(func() {
		if err := b.Remove(context.Background()); err != nil {
			tb.Errorf("removing bucket %s: %v", b.Name, err)
		}
	})
	if t.Ledger != "" {
		if err := Record(t.Ledger, LedgerHeader(t.Endpoint, t.Region), name); err != nil {
			tb.Fatalf("recording bucket %s in %s before creating it: %v", name, envLedger, err)
		}
	}
	in := &s3.CreateBucketInput{Bucket: &b.Name}
	if t.Region != "us-east-1" {
		in.CreateBucketConfiguration = &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraint(t.Region)}
	}
	_, err := b.Admin.CreateBucket(tb.Context(), in)
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok && apiErr.ErrorCode() == "BucketAlreadyOwnedByYou" {
		err = nil
	}
	if err != nil {
		tb.Fatalf("creating bucket %s on %s: %v", b.Name, t.Service, err)
	}
	return b
}

// LedgerHeader is a ledger's first line, naming the service, by its endpoint
// and region, that the buckets the ledger lists are made on. A bucket name
// holds no space, so no name reads as one.
func LedgerHeader(endpoint, region string) string {
	return "endpoint " + endpoint + " " + region
}

// Record appends name to the ledger file, one name a line, as a bucket is
// recorded before it is made. A ledger with no line yet gets header first; one
// whose first line is not header, naming another service or none, is refused
// and left as it was, since its buckets would be on two services, and the
// removal reads them through one. header is trimmed before it is compared or
// written, as the removal reads lines trimmed.
func Record(ledger, header, name string) error {
	header = strings.TrimSpace(header)
	f, err := os.OpenFile(ledger, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	held, err := io.ReadAll(f)
	if err != nil {
		return errors.Join(err, f.Close())
	}
	// The first non-empty line, trimmed.
	first, _, _ := strings.Cut(strings.TrimSpace(string(held)), "\n")
	switch first = strings.TrimSpace(first); first {
	case "":
		name = header + "\n" + name
	case header:
	default:
		return errors.Join(fmt.Errorf("the ledger's first line is %q, not %q: its buckets are on another service, or one it does not name", first, header), f.Close())
	}
	_, err = f.WriteString(name + "\n")
	return errors.Join(err, f.Close())
}

// Remove aborts every multipart upload in progress, then deletes every version
// and delete marker, so that a versioned bucket empties too, then the
// bucket. A bucket already gone, as one the sweep deleted, is removed. Each
// step, and each page of the deletion, has its own deadline under ctx, so a
// bucket of many pages is removed however long it takes.
func (b *Bucket) Remove(ctx context.Context) error {
	step, cancel := context.WithTimeout(ctx, pageTimeout)
	// An abort that fails, as on a service with no multipart listing,
	// matters only if the bucket is then kept.
	aborted := abortUploads(step, b.Admin, b.Name)
	cancel()
	err := deleteVersions(ctx, b.Admin, b.Name, "", time.Time{})
	if err == nil {
		step, cancel := context.WithTimeout(ctx, pageTimeout)
		_, err = b.Admin.DeleteBucket(step, &s3.DeleteBucketInput{Bucket: &b.Name})
		cancel()
	}
	if err == nil || noSuchBucket(err) {
		return nil
	}
	return errors.Join(err, aborted)
}

// abortUploads aborts every multipart upload in progress in bucket, which a
// test killed between its parts leaves, and which may keep the bucket from
// being deleted.
func abortUploads(ctx context.Context, admin *s3.Client, bucket string) error {
	pages := s3.NewListMultipartUploadsPaginator(admin, &s3.ListMultipartUploadsInput{Bucket: &bucket})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, u := range page.Uploads {
			if _, err := admin.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &bucket, Key: u.Key, UploadId: u.UploadId}); err != nil {
				return err
			}
		}
	}
	return nil
}
