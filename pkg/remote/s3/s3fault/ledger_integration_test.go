//go:build integration

package s3fault

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// ledgerCheck passes each request on, keeping its operation's name, and at a
// CreateBucket the names the ledger held when the request was sent.
type ledgerCheck struct {
	next   http.RoundTripper
	ledger string
	mu     sync.Mutex
	ops    []string
	before map[string][]byte // bucket created: the ledger as it stood
}

func (c *ledgerCheck) RoundTrip(req *http.Request) (*http.Response, error) {
	op := awsmiddleware.GetOperationName(req.Context())
	c.mu.Lock()
	c.ops = append(c.ops, op)
	if op == "CreateBucket" {
		held, _ := os.ReadFile(c.ledger)
		c.before[strings.Trim(req.URL.Path, "/")] = held
	}
	c.mu.Unlock()
	return c.next.RoundTrip(req)
}

// A production target keeping a ledger lists no bucket, and records each
// bucket it makes before the CreateBucket that makes it; LocalStack, named as
// a production service, stands in for one.
func TestAProductionTargetWithALedgerListsNoBucket(t *testing.T) {
	at, transport := LocalStack(t)
	var b [8]byte
	_, _ = rand.Read(b[:])
	own := "dittofs-run-" + hex.EncodeToString(b[:])
	createBucket(t, Emulator(t), own)

	ledger := filepath.Join(t.TempDir(), "ledger")
	vars := map[string]string{
		envService: "localstack-as-production", envEndpoint: at, envRegion: emulatorRegion,
		envKeyID: emulatorKeyID, envSecret: emulatorSecret, envBucket: own, envLedger: ledger,
	}
	rec := &ledgerCheck{ledger: ledger, before: map[string][]byte{}}
	target := serviceOn(t, func(k string) string { return vars[k] }, time.Hour, ownPrefix(), time.Now().Add(time.Hour),
		transport, func(rt http.RoundTripper) http.RoundTripper { rec.next = rt; return rec })
	if !target.Production() || target.Ledger != ledger {
		t.Fatalf("serviceOn: production %v, ledger %q; want a production target keeping %s", target.Production(), target.Ledger, ledger)
	}

	fresh := FreshBucket(t, target)

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if slices.Contains(rec.ops, "ListBuckets") {
		t.Errorf("operations sent %v: a ListBuckets, want none on a target keeping a ledger", rec.ops)
	}
	held, ok := rec.before[fresh.Name]
	if !ok {
		t.Fatalf("operations sent %v: no CreateBucket of %s", rec.ops, fresh.Name)
	}
	if header := LedgerHeader(at, emulatorRegion) + "\n"; !bytes.HasPrefix(held, []byte(header)) {
		t.Errorf("the ledger when CreateBucket %s was sent: %q, want it to start with %q", fresh.Name, held, header)
	}
	if !bytes.Contains(held, []byte(fresh.Name+"\n")) {
		t.Errorf("the ledger when CreateBucket %s was sent: %q, want it to list the bucket", fresh.Name, held)
	}
}

// Remove deletes a bucket holding a multipart upload in progress, which keeps
// some services from deleting it, by aborting the upload first.
func TestRemoveAbortsAMultipartUpload(t *testing.T) {
	target := Emulator(t)
	b := FreshBucket(t, target)
	if _, err := target.Admin.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{Bucket: &b.Name, Key: aws.String("k")}); err != nil {
		t.Fatalf("CreateMultipartUpload in %s: %v", b.Name, err)
	}
	if err := b.Remove(t.Context()); err != nil {
		t.Fatalf("Remove of %s with an upload in progress: %v", b.Name, err)
	}
	if !gone(t, target.Admin, b.Name) {
		t.Errorf("bucket %s after Remove: still there, want it gone", b.Name)
	}
}
