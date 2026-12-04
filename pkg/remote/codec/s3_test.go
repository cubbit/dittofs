//go:build integration

package codec

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/s3"
	"github.com/cubbit/dittofs/pkg/remote/s3/s3fault"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// noCalls is an S3 Recorder that keeps nothing: the test asserts on the
// codec's chunks and series, not the store's.
type noCalls struct{}

func (noCalls) Call(string, string, string, time.Duration, int64) {}
func (noCalls) ConnOpened()                                       {}
func (noCalls) ForeignKey()                                       {}
func (noCalls) Capability(string, string, bool)                   {}

// s3Limit is the connection limit of openS3's client.
const s3Limit = 4

// openS3 opens the S3 store on a fresh namespace of the target Service names,
// every request through the target's fault transport, with each put checksum
// stripped so the capability check chooses the ETag and the store takes no
// checksum, as the codec's put needs. The client takes blocks of up to
// maxBlock bytes; it returns the target too.
func openS3(t testing.TB, maxBlock int64) (remote.Store, *s3fault.Transport, s3fault.Target) {
	t.Helper()
	// The target before the watch: its first connection to the endpoint, on
	// some platforms, leaves a descriptor open for the life of the process.
	// Its admin client drops its idle connections before the watch's check.
	tg := s3fault.Service(t)
	prof.Watch(t, prof.Options{})
	if hc, ok := tg.Admin.Options().HTTPClient.(*http.Client); ok {
		t.Cleanup(hc.CloseIdleConnections)
	}

	var tr *s3fault.Transport
	c, err := s3.NewClient(s3.ClientConfig{
		Endpoint:        tg.Endpoint,
		Region:          tg.Region,
		Bucket:          tg.Bucket,
		AccessKeyID:     tg.AccessKeyID.Value(),
		SecretAccessKey: tg.SecretAccessKey.Value(),
		TrustRoots:      tg.Transport.TLSClientConfig.RootCAs,
		Limit:           s3Limit,
		MaxBlockSize:    maxBlock,
	}, s3.Deps{
		Logger:    slog.New(slog.DiscardHandler),
		Dial:      tg.Transport.DialContext,
		Recorder:  noCalls{},
		Transport: func(rt http.RoundTripper) http.RoundTripper { tr = tg.New(rt, nil); return tr },
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	// ponytail: strips every put checksum so the store chooses the ETag,
	// because the codec's put refuses a store that takes a checksum. Drop the
	// strip and the ChecksumNone check once that put serves such a store, so
	// the row runs on the checksum the service itself offers.
	tr.Inject(s3fault.Rule{Op: "PutObject"}, s3fault.StripHeaders("Content-Md5", "X-Amz-Sdk-Checksum-Algorithm",
		"X-Amz-Checksum-Crc32", "X-Amz-Checksum-Crc32c", "X-Amz-Checksum-Crc64nvme", "X-Amz-Checksum-Sha1", "X-Amz-Checksum-Sha256"))

	st, _, err := s3.Open(t.Context(), c, tg.Namespace(t), remote.Mutable)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if got := st.Checksum(); got != remote.ChecksumNone {
		t.Fatalf("the store takes checksum kind %v, want ChecksumNone, the ETag", got)
	}
	return st, tr, tg
}

// A byte flipped past the envelope in a ranged get's reply from the S3 store
// fails the chunk ErrCorrupt, counted as a hash failure, and yields no chunk;
// the same get without the flip yields the chunk.
func TestRangedGetOfAFlippedBodyOverS3(t *testing.T) {
	st, tr, _ := openS3(t, 256<<10)

	recs := &records{m: map[remote.Name][]transform.Encoded{}, missing: fmt.Errorf("no block record: %w", remote.ErrNotFound)}
	ch := newChain(t, keystest.NewMemory())
	rec := &series{}
	s, err := New(st, Config{
		Namespace: testNS,
		Chain:     ch,
		ChunkID:   testChunkID,
		Name:      testName,
		Census:    recs.lookup,
		MaxChunk:  64 << 10,
		Version:   1,
	}, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, CPU: tokens{&trace{}}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	pin, err := ch.Pin(t.Context(), testNS)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	t.Cleanup(pin.Release)
	cs := chunks(4, 1000)
	name := nameOf(pin, cs)
	p := s.NewPut(name, testNonce, pin, seq(cs))
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("Attempt: %v", err)
	}
	ranges, census := p.Stored()
	recs.m[name] = census
	want := ranges[2:3]

	tr.Inject(s3fault.Rule{Op: "GetObject", Times: 1}, s3fault.FlipByte(want[0].Range.Len-1))
	r := collect(s.Get(t.Context(), name, want, remote.Meter{}))
	if len(r.chunks) != 0 || len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) {
		t.Errorf("a ranged get of body 2, its last byte flipped, yielded %d chunks and %v, want no chunk and one ErrCorrupt", len(r.chunks), r.errs)
	}
	if _, f := rec.snapshot(); !slices.Equal(f, []string{"hash"}) {
		t.Errorf("verification failures %q, want one hash", f)
	}

	r = collect(s.Get(t.Context(), name, want, remote.Meter{}))
	if len(r.errs) != 0 || len(r.chunks) != 1 {
		t.Fatalf("the same ranged get unflipped yielded %d chunks and %v, want chunk 2 alone", len(r.chunks), r.errs)
	}
	if got := r.chunks[0].Hash; got != cs[2].Hash {
		t.Errorf("the unflipped get's chunk hash: got %x, want %x, chunk 2's", got, cs[2].Hash)
	}
	if got := r.chunks[0].Bytes; !bytes.Equal(got, cs[2].Bytes) {
		t.Errorf("the unflipped get's chunk bytes: got %d bytes %.16x, want chunk 2's %d bytes %.16x", len(got), got, len(cs[2].Bytes), cs[2].Bytes)
	}
	if _, f := rec.snapshot(); !slices.Equal(f, []string{"hash"}) {
		t.Errorf("verification failures after the unflipped get %q, want still one hash", f)
	}
}
