//go:build integration

package s3

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/s3/s3fault"
)

// rig is a row's target, whose bucket clients under test reach through a
// recording fault transport, and whose own SDK client, Target.Admin, reads
// back what the service holds.
type rig struct {
	tg s3fault.Target
}

// targetOf is the target a row runs against: s3fault.Service, the variables'
// service or LocalStack; s3fault.Emulator, LocalStack whatever the variables
// say, for a row that pins a fact of LocalStack's; or freshService, for a row
// that changes its bucket's settings.
type targetOf func(testing.TB) s3fault.Target

// freshService is Service's target on a bucket of the row's own, so a row
// that sets the bucket's settings changes none of the runner's bucket:
// LocalStack's is a fresh bucket already.
func freshService(tb testing.TB) s3fault.Target {
	tg := s3fault.Service(tb)
	if tg.Production() {
		tg.Bucket = s3fault.FreshBucket(tb, tg).Name
	}

	return tg
}

// productionRun reports whether the DITTOFS_TEST_S3_* variables name a
// production service, without making a target: s3fault.Service reads the
// same variable, and fails a run that sets it but not the others.
func productionRun() bool { return os.Getenv("DITTOFS_TEST_S3_ENDPOINT") != "" }

// newRig takes the row's target from target, then watches the test for
// leaked goroutines and descriptors.
func newRig(t *testing.T, target targetOf) *rig {
	t.Helper()

	tg := target(t)
	watch(t, tg)

	return &rig{tg: tg}
}

// watch watches the test for leaks once its targets are made: each target's
// first connection, LocalStack's handshake or a production service's sweep,
// is then outside the watch, since on some platforms the process's first
// connection to an endpoint leaves a descriptor open for its life. The
// targets' admin clients drop their idle connections before the watch's
// check, which a cleanup registered before the watch would run after.
func watch(t testing.TB, tgs ...s3fault.Target) {
	t.Helper()

	prof.Watch(t, prof.Options{})

	for _, tg := range tgs {
		if c, ok := tg.Admin.Options().HTTPClient.(*http.Client); ok {
			t.Cleanup(c.CloseIdleConnections)
		}
	}
}

// config is a client configuration on the rig's target, its limit and
// largest block the tests' own.
func (r *rig) config() ClientConfig {
	return ClientConfig{
		Endpoint:        r.tg.Endpoint,
		Region:          r.tg.Region,
		Bucket:          r.tg.Bucket,
		AccessKeyID:     r.tg.AccessKeyID.Value(),
		SecretAccessKey: r.tg.SecretAccessKey.Value(),
		TrustRoots:      r.tg.Transport.TLSClientConfig.RootCAs,
		Limit:           4,
		MaxBlockSize:    testMaxBlock,
	}
}

// deps are a client's dependencies on the rig's target: its dial, and its
// every request through the target's fault transport applying f, kept in
// *tr.
func (r *rig) deps(log *slog.Logger, rec Recorder, tr **s3fault.Transport, f s3fault.Fault) Deps {
	return Deps{
		Logger:    log,
		Recorder:  rec,
		Dial:      r.tg.Transport.DialContext,
		Transport: func(rt http.RoundTripper) http.RoundTripper { *tr = r.tg.New(rt, f); return *tr },
	}
}

// open opens a store under a fresh namespace on a new client in class (""
// for the default), the check's choice set to ch, with f scheduling each
// request's fault. It returns the store, the transport every request of the
// client passes through, the recorder and the log sink.
func (r *rig) open(t *testing.T, class string, ch choice, f s3fault.Fault) (*store, *s3fault.Transport, *calls, *logs) {
	t.Helper()

	var tr *s3fault.Transport
	rec, l := &calls{}, &logs{}

	cfg := r.config()
	cfg.StorageClass = class

	c, err := NewClient(cfg, r.deps(slog.New(slog.NewJSONHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug})), rec, &tr, f))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	s, err := open(c, r.tg.Namespace(t), remote.Mutable, r.onService(t, ch))
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	return s, tr, rec, l
}

// onService is ch on the rig's target: on LocalStack ch itself; on a
// production service, a choice that proves a mechanism becomes the one the
// service's own check proved, with ch's batch delete, since a forced
// mechanism the service does not check would pretend a check it never made.
// A row that asserts a mechanism's own behaviour runs through mechanismRuns,
// which forces nothing on a production service.
//
// ponytail: the rows pass the block's CRC32C as its sum, which the ETag
// mode ignores and the CRC32C mode takes, the two mechanisms the measured
// services' checks choose. A service whose check chooses Content-MD5 refuses
// that sum ErrInvalid: pass the sum of the store's own mechanism when one is
// measured.
func (r *rig) onService(t *testing.T, ch choice) choice {
	t.Helper()

	if !r.tg.Production() || !ch.proved {
		return ch
	}

	c := r.probe(t).choice
	c.batch = ch.batch

	return c
}

// probed is what a production service's own check found, with no fault: the
// choice it made and the features it recorded missing.
type probed struct {
	choice choice
	lacks  []feature
}

// probes holds each production service's probe, by endpoint and region, so a
// test binary checks each service once.
//
// ponytail: keyed by endpoint and region only, so the probe is measured on
// whichever bucket first asks for it, normally the runner's, and a setting on
// that bucket that refuses the open fails the row that asked. Key it by bucket
// too when rows on one service run against buckets with different settings.
var probes = struct {
	sync.Mutex
	m map[string]probed
}{m: map[string]probed{}}

// probe is what the target's own check finds, made once per service in the
// test binary: one checked open, on the target's credentials, of a namespace
// of its own at the open rows' largest block. LocalStack's is never probed:
// the rows there assert its choice and that it lacks nothing.
func (r *rig) probe(t *testing.T) probed {
	t.Helper()

	if !r.tg.Production() {
		return probed{}
	}

	key := r.tg.Endpoint + " " + r.tg.Region

	probes.Lock()
	defer probes.Unlock()

	if p, ok := probes.m[key]; ok {
		return p
	}

	var tr *s3fault.Transport
	rec := &calls{}

	cfg := r.config()
	cfg.MaxBlockSize = openBlock

	c, err := NewClient(cfg, r.deps(slog.New(slog.DiscardHandler), rec, &tr, nil))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Close() }()

	s, _, err := Open(t.Context(), c, r.tg.Namespace(t), remote.Mutable)
	if err != nil {
		t.Fatalf("Open on %s with no fault: %v", r.tg, err)
	}
	defer func() { _ = s.Close() }()

	p := probed{choice: s.(*store).choice}
	for _, cp := range rec.capabilities() {
		for f := range featureCount {
			if !cp.present && cp.feature == f.String() {
				p.lacks = append(p.lacks, f)
			}
		}
	}

	probes.m[key] = p

	return p
}

// stored is what the service holds at key, ok false when it holds nothing.
func (r *rig) stored(t *testing.T, key string) (body []byte, ok bool) {
	t.Helper()

	out, err := r.tg.Admin.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &r.tg.Bucket, Key: &key})
	if _, missing := errors.AsType[*types.NoSuchKey](err); missing {
		return nil, false
	}
	if err != nil {
		t.Fatalf("GetObject %s: %v", key, err)
	}
	defer func() { _ = out.Body.Close() }()

	b, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatalf("reading %s: %v", key, err)
	}

	return b, true
}

// crc is the CRC32C mode, the one LocalStack enforces.
var crc = choice{proved: true, sum: remote.ChecksumCRC32C}

// integrityMode is an integrity mechanism a check can prove, with the sum a put of b
// carries and the one header that carries it ("" for none).
type integrityMode struct {
	name   string
	ch     choice
	sum    func(b []byte) []byte
	header string
}

// modes are the three integrity mechanisms.
var modes = []integrityMode{
	{"crc32c", crc, crc32cOf, "X-Amz-Checksum-Crc32c"},
	{"content-md5", choice{proved: true, sum: remote.ChecksumMD5}, func(b []byte) []byte { s := md5.Sum(b); return s[:] }, "Content-Md5"},
	{"etag", choice{proved: true, sum: remote.ChecksumNone}, func([]byte) []byte { return nil }, ""},
}

// mechanismRun is one run of a row that runs in a forced integrity
// mechanism: the mode it runs in and the rig it runs on, or why it cannot run.
type mechanismRun struct {
	integrityMode
	rig  *rig
	skip string
}

// mechanismRuns are the runs of a row that forces an integrity mechanism,
// under one watch of the test: each mode of want on LocalStack, whatever the
// variables say, forced through the choice; and on a production service once
// more, in the mode its own check chose, under that choice, since a service
// keeps what it was told is wrong under a mechanism it does not check, and
// returns no checksum it does not hold. A production run whose mode want does
// not hold is named for the row to skip.
func mechanismRuns(t *testing.T, want []integrityMode) []mechanismRun {
	t.Helper()

	// Each target made before the watch; the production one only when the
	// variables name one, so a run on LocalStack makes no second bucket.
	ls := &rig{tg: s3fault.Emulator(t)}

	var prod *rig
	if productionRun() {
		prod = &rig{tg: s3fault.Service(t)}
		watch(t, ls.tg, prod.tg)
	} else {
		watch(t, ls.tg)
	}

	var runs []mechanismRun
	for _, m := range want {
		runs = append(runs, mechanismRun{integrityMode: m, rig: ls})
	}

	if prod == nil {
		return runs
	}

	ch := prod.probe(t).choice
	for _, m := range want {
		if m.ch.sum == ch.sum {
			m.name, m.ch = prod.tg.Service+"_"+m.name, ch
			return append(runs, mechanismRun{integrityMode: m, rig: prod})
		}
	}

	return append(runs, mechanismRun{integrityMode: integrityMode{name: prod.tg.Service}, rig: prod,
		skip: fmt.Sprintf("the check on %s chose %v, a mechanism this row does not run in", prod.tg.Service, ch.sum)})
}

func crc32cOf(b []byte) []byte {
	return binary.BigEndian.AppendUint32(nil, crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli)))
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)

	return b
}

// integrityHeaders are the headers of h that carry a body's checksum.
func integrityHeaders(h http.Header) []string {
	var out []string
	for k := range h {
		if k == "Content-Md5" || strings.HasPrefix(k, "X-Amz-Checksum-") || k == "X-Amz-Sdk-Checksum-Algorithm" {
			out = append(out, k)
		}
	}

	return out
}

func TestPutStoresTheBlockInEachMode(t *testing.T) {
	for _, m := range mechanismRuns(t, modes) {
		t.Run(m.name, func(t *testing.T) {
			if m.skip != "" {
				t.Skip(m.skip)
			}

			r := m.rig
			s, tr, rec, l := r.open(t, "", m.ch, nil)
			name := remote.Name{1, 2, 3}

			first, second := randomBytes(64<<10), randomBytes(1000)
			for _, b := range [][]byte{first, second} {
				if err := s.Put(t.Context(), name, bytes.NewReader(b), int64(len(b)), m.sum(b)); err != nil {
					t.Fatalf("Put of %d bytes: %v", len(b), err)
				}
			}

			// The second put replaced the first.
			if got, ok := r.stored(t, s.blockKey(name)); !ok || !bytes.Equal(got, second) {
				t.Errorf("the service holds %d bytes (present %v) under the name, want the second put's %d", len(got), ok, len(second))
			}

			reqs := tr.Requests()
			if len(reqs) != 2 {
				t.Fatalf("%d requests reached the transport, want 2 PutObject", len(reqs))
			}

			bodies := [][]byte{first, second}
			for i, q := range reqs {
				if q.Op != "PutObject" || q.Key != s.blockKey(name) {
					t.Errorf("request %d: %s of %q, want PutObject of %q", i, q.Op, q.Key, s.blockKey(name))
				}

				got, want := integrityHeaders(q.Header), []string{m.header}
				if m.header == "" {
					want = nil
				}
				if !slices.Equal(got, want) {
					t.Errorf("request %d carried integrity headers %v, want %v", i, got, want)
				}
				if m.header != "" && q.Header.Get(m.header) != base64.StdEncoding.EncodeToString(m.sum(bodies[i])) {
					t.Errorf("request %d: %s %q, want the base64 of the body's raw digest", i, m.header, q.Header.Get(m.header))
				}

				for k := range q.Header {
					if strings.HasPrefix(k, "If-") {
						t.Errorf("request %d carried the conditional header %s", i, k)
					}
				}

				if got := q.Header.Get("X-Amz-Storage-Class"); got != "STANDARD" {
					t.Errorf("request %d: x-amz-storage-class %q, want STANDARD", i, got)
				}
			}

			if got := rec.all(); len(got) != 2 || got[0] != (recordedCall{"put", "ok", "", int64(len(first))}) || got[1] != (recordedCall{"put", "ok", "", int64(len(second))}) {
				t.Errorf("recorded %+v, want two puts, ok, of %d and %d bytes", got, len(first), len(second))
			}

			if got := l.records(t); len(got) != 0 {
				t.Errorf("a put that succeeded logged %v", got)
			}
		})
	}
}

func TestPutWithNothingProvedSendsNothing(t *testing.T) {
	r := newRig(t, s3fault.Service)
	s, tr, _, _ := r.open(t, "", choice{}, nil)

	if err := s.Put(t.Context(), remote.Name{1}, strings.NewReader("x"), 1, crc32cOf([]byte("x"))); !errors.Is(err, remote.ErrInvalid) {
		t.Errorf("Put = %v, want ErrInvalid", err)
	}

	if got := tr.Requests(); len(got) != 0 {
		t.Errorf("%d requests reached the transport, want none", len(got))
	}

	if _, ok := r.stored(t, s.blockKey(remote.Name{1})); ok {
		t.Error("the service holds an object under the name")
	}
}

func TestPutWritesTheConfiguredStorageClass(t *testing.T) {
	r := newRig(t, s3fault.Emulator)
	s, _, _, _ := r.open(t, "STANDARD_IA", crc, nil)
	b := []byte("a block")

	if err := s.Put(t.Context(), remote.Name{1}, bytes.NewReader(b), int64(len(b)), crc32cOf(b)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	key := s.blockKey(remote.Name{1})
	out, err := r.tg.Admin.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &r.tg.Bucket, Key: &key})
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}

	if out.StorageClass != types.StorageClassStandardIa {
		t.Errorf("LocalStack reports the class %q, want STANDARD_IA", out.StorageClass)
	}
}

// LocalStack answers a wrong sum under either header 400 BadDigest, so the
// check's recorded rejection is not what makes these ErrCorrupt there; a unit
// test covers that. A production service's answer is the one its own check
// recorded.
func TestPutOfAWrongSumIsCorrupt(t *testing.T) {
	b := []byte("a block whose sum is wrong")

	for _, m := range mechanismRuns(t, modes[:2]) {
		t.Run(m.name, func(t *testing.T) {
			if m.skip != "" {
				t.Skip(m.skip)
			}

			r := m.rig
			s, _, rec, l := r.open(t, "", m.ch, nil)
			name := remote.Name{9}

			sum := m.sum(b)
			sum[0] ^= 1

			if err := s.Put(t.Context(), name, bytes.NewReader(b), int64(len(b)), sum); !errors.Is(err, remote.ErrCorrupt) {
				t.Errorf("Put = %v, want ErrCorrupt", err)
			}

			if _, ok := r.stored(t, s.blockKey(name)); ok {
				t.Error("the service stored the object whose sum it refused")
			}

			if got := rec.all(); len(got) != 1 || got[0].op != "put" || got[0].result != "corrupt" {
				t.Errorf("recorded %+v, want one put, corrupt", got)
			}

			got := l.records(t)
			if len(got) != 1 || got[0]["level"] != "WARN" || got[0]["block"] != hex.EncodeToString(name[:]) {
				t.Errorf("logged %v, want one Warn naming the block", got)
			}
		})
	}
}

func TestPutOfAWrongLengthStreamStoresNothing(t *testing.T) {
	r := newRig(t, s3fault.Service)
	s, _, rec, _ := r.open(t, "", crc, nil)
	b := randomBytes(100 << 10)

	for _, tc := range []struct {
		why  string
		body []byte
		size int64
	}{
		{"a byte short", b[:len(b)-1], int64(len(b))},
		{"a byte long", b, int64(len(b) - 1)},
	} {
		name := remote.Name{byte(len(tc.why))}

		// The sum is of the declared bytes, so only the length is wrong.
		err := s.Put(t.Context(), name, bytes.NewReader(tc.body), tc.size, crc32cOf(b[:tc.size]))
		if !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("Put [%s] = %v, want ErrInvalid", tc.why, err)
		}

		if _, ok := r.stored(t, s.blockKey(name)); ok {
			t.Errorf("Put [%s]: the service holds an object under the name", tc.why)
		}
	}

	if got := rec.all(); len(got) != 2 || got[0].result != "invalid" || got[1].result != "invalid" {
		t.Errorf("recorded %+v, want two puts, invalid", got)
	}
}

func TestPutReturnsTheReadersOwnError(t *testing.T) {
	r := newRig(t, s3fault.Service)
	s, _, rec, _ := r.open(t, "", crc, nil)
	b := randomBytes(64 << 10)
	errBody := errors.New("the journal's reader failed")
	name := remote.Name{5}

	body := io.MultiReader(bytes.NewReader(b[:1000]), iotest.ErrReader(errBody))
	err := s.Put(t.Context(), name, body, int64(len(b)), crc32cOf(b))
	if !errors.Is(err, errBody) {
		t.Errorf("Put = %v, want the reader's own error", err)
	}
	for _, sentinel := range []error{remote.ErrNotFound, remote.ErrInvalid, remote.ErrDenied, remote.ErrTransient, remote.ErrCorrupt} {
		if errors.Is(err, sentinel) {
			t.Errorf("Put = %v, which wraps %v; want the reader's error alone", err, sentinel)
		}
	}

	if _, ok := r.stored(t, s.blockKey(name)); ok {
		t.Error("the service holds an object under the name")
	}

	if got := rec.all(); len(got) != 1 || got[0].result != "local" {
		t.Errorf("recorded %+v, want one put, local", got)
	}
}

func TestPutRecordsADenialsCause(t *testing.T) {
	r := newRig(t, s3fault.Service)
	s, tr, rec, _ := r.open(t, "", crc, nil)
	tr.Inject(s3fault.Rule{Op: "PutObject"}, s3fault.Answer(http.StatusForbidden, "AccessDenied", nil))
	b := []byte("x")

	err := s.Put(t.Context(), remote.Name{1}, bytes.NewReader(b), 1, crc32cOf(b))
	if d, ok := errors.AsType[*remote.DeniedError](err); !ok || d.Cause != remote.CauseAccess {
		t.Errorf("Put = %v, want ErrDenied of cause access", err)
	}

	if got := rec.all(); len(got) != 1 || got[0].result != "denied" || got[0].cause != "access" {
		t.Errorf("recorded %+v, want one put, denied, access", got)
	}
}

// pattern is a reader of n bytes that allocates nothing per read.
type pattern struct{ n int64 }

func (p *pattern) Read(b []byte) (int, error) {
	if p.n == 0 {
		return 0, io.EOF
	}

	k := min(int64(len(b)), p.n)
	for i := range b[:k] {
		b[i] = byte(p.n - int64(i))
	}
	p.n -= k

	return int(k), nil
}

// TestPutAllocatesFlat bounds the bytes a put allocates: at 8 MiB no more than
// a fixed slack over 1 MiB, so neither the store nor the SDK holds the block.
func TestPutAllocatesFlat(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector's allocations make the count meaningless")
	}

	r := newRig(t, s3fault.Service)
	s, _, _, _ := r.open(t, "", crc, nil)

	perPut := func(size int64) uint64 {
		b, _ := io.ReadAll(&pattern{size})
		sum := crc32cOf(b)

		const puts = 4
		var before, after runtime.MemStats

		// One put first, so the connection and the pool are in place.
		put := func() {
			if err := s.Put(t.Context(), remote.Name{1}, &pattern{size}, size, sum); err != nil {
				t.Fatalf("Put of %d bytes: %v", size, err)
			}
		}
		put()

		runtime.GC()
		runtime.ReadMemStats(&before)
		for range puts {
			put()
		}
		runtime.ReadMemStats(&after)

		return (after.TotalAlloc - before.TotalAlloc) / puts
	}

	small, large := perPut(1<<20), perPut(8<<20)

	const slack = 256 << 10
	if small > slack {
		t.Errorf("a put of 1 MiB allocates %d bytes, more than %d: the block is buffered", small, slack)
	}
	if large > small+slack {
		t.Errorf("a put allocates %d bytes at 8 MiB and %d at 1 MiB, more than %d apart: the block is buffered", large, small, slack)
	}

	t.Logf("bytes allocated per put: %d at 1 MiB, %d at 8 MiB", small, large)
}
