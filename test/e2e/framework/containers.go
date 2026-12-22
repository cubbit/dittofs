//go:build e2e

package framework

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// LocalstackHelper manages an S3-compatible emulator (Localstack or MinIO)
// for tests. The bucket/list/cleanup helpers below are emulator-agnostic — they
// only need Endpoint, Client, and the per-emulator credentials.
type LocalstackHelper struct {
	T         *testing.T
	Container testcontainers.Container
	Endpoint  string
	Client    *s3.Client
	Buckets   []string

	// AccessKey/SecretKey are the static credentials the emulator accepts.
	// They default to "test"/"test" (Localstack) when empty; MinIO overrides
	// them. DittoFS shares are configured with these same values.
	AccessKey string
	SecretKey string
}

// Shared Localstack container for E2E tests (started once per test run)
var sharedLocalstackHelper *LocalstackHelper

// NewLocalstackHelper creates or returns a shared Localstack helper.
func NewLocalstackHelper(t *testing.T) *LocalstackHelper {
	t.Helper()

	// Reuse shared container if available
	if sharedLocalstackHelper != nil {
		return sharedLocalstackHelper
	}

	ctx := context.Background()

	// Check if external Localstack is configured via environment
	if endpoint := os.Getenv("LOCALSTACK_ENDPOINT"); endpoint != "" {
		helper := &LocalstackHelper{
			T:        t,
			Endpoint: endpoint,
			Buckets:  make([]string, 0),
		}
		helper.createClient()
		sharedLocalstackHelper = helper
		return helper
	}

	// Start Localstack container using testcontainers
	// Use a longer timeout (3 minutes) because Localstack can be slow to start,
	// especially on first run when images need to be pulled.
	// Note: Localstack 3.0+ defaults to HTTPS, but we can use GATEWAY_LISTEN to force HTTP.
	req := testcontainers.ContainerRequest{
		Image:        "localstack/localstack:3.0",
		ExposedPorts: []string{"4566/tcp"},
		Env: map[string]string{
			"SERVICES":              "s3",
			"EAGER_SERVICE_LOADING": "1",
			"GATEWAY_LISTEN":        "0.0.0.0:4566", // Force HTTP mode (no TLS)
		},
		WaitingFor: wait.ForAll(
			wait.ForListeningPort("4566/tcp"),
			wait.ForHTTP("/_localstack/health").
				WithPort("4566/tcp"),
		).WithDeadline(3 * time.Minute),
	}

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if err != nil {
		t.Fatalf("failed to start localstack container: %v", err)
	}

	host, err := container.Host(ctx)
	if err != nil {
		_ = container.Terminate(ctx)
		t.Fatalf("failed to get container host: %v", err)
	}

	port, err := container.MappedPort(ctx, "4566")
	if err != nil {
		_ = container.Terminate(ctx)
		t.Fatalf("failed to get container port: %v", err)
	}

	endpoint := fmt.Sprintf("http://%s:%s", host, port.Port())

	helper := &LocalstackHelper{
		T:         t,
		Container: container,
		Endpoint:  endpoint,
		Buckets:   make([]string, 0),
	}

	helper.createClient()
	sharedLocalstackHelper = helper

	return helper
}

// createClient creates an S3 client configured for Localstack.
func (lh *LocalstackHelper) createClient() {
	lh.T.Helper()

	ctx := context.Background()

	accessKey, secretKey := lh.AccessKey, lh.SecretKey
	if accessKey == "" || secretKey == "" {
		accessKey, secretKey = "test", "test"
	}

	cfg, err := awsConfig.LoadDefaultConfig(ctx,
		awsConfig.WithRegion("us-east-1"),
		awsConfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			accessKey, secretKey, "",
		)),
	)
	if err != nil {
		lh.T.Fatalf("Failed to load AWS config: %v", err)
	}

	lh.Client = s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = &lh.Endpoint
		o.UsePathStyle = true
	})
}

// CreateBucket creates a new S3 bucket and registers it for cleanup.
func (lh *LocalstackHelper) CreateBucket(ctx context.Context, bucketName string) error {
	lh.T.Helper()

	_, err := lh.Client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String(bucketName),
	})
	if err != nil {
		return fmt.Errorf("failed to create bucket %s: %w", bucketName, err)
	}

	lh.Buckets = append(lh.Buckets, bucketName)
	return nil
}

// S3ObjectInfo is a minimal projection of an S3 ListObjects entry used
// by dedup ratio assertions.
type S3ObjectInfo struct {
	Key  string
	Size int64
}

// listAllObjects paginates ListObjectsV2 (max 1000 entries/page) and returns
// every object under prefix in bucket. It is the single enumeration primitive
// behind both ListS3PrefixWithSizes and CleanupBucket.
func (lh *LocalstackHelper) listAllObjects(ctx context.Context, bucket, prefix string) ([]types.Object, error) {
	var out []types.Object
	var continuation *string
	for {
		resp, err := lh.Client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(bucket),
			Prefix:            aws.String(prefix),
			ContinuationToken: continuation,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, resp.Contents...)
		if resp.IsTruncated == nil || !*resp.IsTruncated {
			break
		}
		continuation = resp.NextContinuationToken
	}
	return out, nil
}

// ListS3PrefixWithSizes lists all objects under the given prefix in
// the given bucket, returning their key + size. DEDUP-02 + DEDUP-03
// use this for byte-summation assertions.
func (lh *LocalstackHelper) ListS3PrefixWithSizes(t *testing.T, bucket, prefix string) []S3ObjectInfo {
	t.Helper()
	if lh.Client == nil {
		t.Fatalf("ListS3PrefixWithSizes: S3 client not initialized")
	}
	objs, err := lh.listAllObjects(context.Background(), bucket, prefix)
	if err != nil {
		t.Fatalf("ListS3PrefixWithSizes: list %s/%s: %v", bucket, prefix, err)
	}
	out := make([]S3ObjectInfo, 0, len(objs))
	for _, obj := range objs {
		var size int64
		if obj.Size != nil {
			size = *obj.Size
		}
		key := ""
		if obj.Key != nil {
			key = *obj.Key
		}
		out = append(out, S3ObjectInfo{Key: key, Size: size})
	}
	return out
}

// ListS3Prefix is the name-only sibling of ListS3PrefixWithSizes.
// Used by tests that only need to count objects, not bytes.
func (lh *LocalstackHelper) ListS3Prefix(t *testing.T, bucket, prefix string) []string {
	t.Helper()
	objs := lh.ListS3PrefixWithSizes(t, bucket, prefix)
	keys := make([]string, len(objs))
	for i, o := range objs {
		keys[i] = o.Key
	}
	return keys
}

// CleanupBucket removes a bucket and all its contents if it exists.
func (lh *LocalstackHelper) CleanupBucket(ctx context.Context, bucketName string) {
	objs, err := lh.listAllObjects(ctx, bucketName, "")
	if err != nil {
		return // Bucket does not exist or is inaccessible; nothing to do.
	}
	toDelete := make([]types.ObjectIdentifier, len(objs))
	for i, obj := range objs {
		toDelete[i] = types.ObjectIdentifier{Key: obj.Key}
	}

	// Delete in batches of up to 1000 (S3 DeleteObjects limit).
	const batchSize = 1000
	for i := 0; i < len(toDelete); i += batchSize {
		end := i + batchSize
		if end > len(toDelete) {
			end = len(toDelete)
		}
		_, err := lh.Client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(bucketName),
			Delete: &types.Delete{Objects: toDelete[i:end]},
		})
		if err != nil {
			lh.T.Logf("CleanupBucket: failed to delete objects from %s: %v", bucketName, err)
		}
	}

	if _, err := lh.Client.DeleteBucket(ctx, &s3.DeleteBucketInput{
		Bucket: aws.String(bucketName),
	}); err != nil {
		lh.T.Logf("CleanupBucket: failed to delete bucket %s: %v", bucketName, err)
	}
}

// CheckLocalstackAvailable checks if Localstack is available.
func CheckLocalstackAvailable(t *testing.T) bool {
	t.Helper()

	if endpoint := os.Getenv("LOCALSTACK_ENDPOINT"); endpoint != "" {
		helper := &LocalstackHelper{
			T:        t,
			Endpoint: endpoint,
			Buckets:  make([]string, 0),
		}
		helper.createClient()

		ctx := context.Background()
		_, err := helper.Client.ListBuckets(ctx, &s3.ListBucketsInput{})
		return err == nil
	}

	// With testcontainers, we can always start the container on demand
	return true
}

// imagePullTimeout bounds the registry probe in imageObtainable. It mirrors the
// three-minute container wait the emulator helpers already allow, so a slow pull
// that would have succeeded at container-start time is not refused here.
const imagePullTimeout = 3 * time.Minute

// imageObtainable reports whether the Docker daemon can supply image: already
// present locally, or pullable from its registry. A guard that assumes Docker
// can pull any tag converts "emulator unavailable" into a permanently red run.
func imageObtainable(ctx context.Context, image string) bool {
	provider, err := testcontainers.NewDockerProvider()
	if err != nil {
		return false
	}
	defer func() { _ = provider.Close() }()

	if images, err := provider.ListImages(ctx); err == nil {
		for _, img := range images {
			if img.Name == image {
				return true
			}
		}
	}

	pullCtx, cancel := context.WithTimeout(ctx, imagePullTimeout)
	defer cancel()
	return provider.PullImage(pullCtx, image) == nil
}
