package s3fault

import (
	"context"
	"crypto/rand"
	"errors"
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
// among them), and at cleanup deletes every version and delete marker, then
// the bucket; a cleanup that fails is an error naming the bucket, so a leak
// is seen. It aborts no multipart upload, since nothing that uses it starts
// one.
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
		if err := b.remove(context.Background()); err != nil {
			tb.Errorf("removing bucket %s: %v", b.Name, err)
		}
	})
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

// remove deletes every version and delete marker, so that a versioned bucket
// empties too, then the bucket. A bucket already gone, as one the sweep
// deleted, is removed.
func (b *Bucket) remove(ctx context.Context) error {
	err := deleteVersions(ctx, b.Admin, b.Name, "", time.Time{})
	if err == nil {
		_, err = b.Admin.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &b.Name})
	}
	if noSuchBucket(err) {
		return nil
	}
	return err
}
