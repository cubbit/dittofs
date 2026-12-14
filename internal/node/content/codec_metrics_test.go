package content

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// The values RFC 4 §4.12 names for the codec, restated.
var (
	rfcKinds      = []string{"hash", "name", "version", "malformed"}
	rfcDirections = []string{"encode", "decode"}
)

func codecHolder(t *testing.T, m *metrics.Metrics, store string) *codecRecorder {
	r, release := newCodecRecorder(m, store)
	t.Cleanup(release)
	return r
}

func codecScrape(t *testing.T, m *metrics.Metrics) (map[string]float64, map[string][]string) {
	t.Helper()
	samples, labels, _ := samplesOf(t, m, "dittofs_codec_")
	return samples, labels
}

func failKey(store, kind string) string {
	return fmt.Sprintf("dittofs_codec_verify_failures_total{kind=%s,store=%s}", kind, store)
}

func codecSecondsKey(store, dir string) string {
	return fmt.Sprintf("dittofs_codec_seconds_count{direction=%s,store=%s}", dir, store)
}

// codecWant is every codec series a recorder for store exports before any
// call, at 0, but codec_seconds' sums, which codecDiff leaves out.
func codecWant(store string) map[string]float64 {
	w := map[string]float64{
		"dittofs_codec_chunks_verified_total{store=" + store + "}":  0,
		"dittofs_codec_measuring_passes_total{store=" + store + "}": 0,
	}
	for _, k := range rfcKinds {
		w[failKey(store, k)] = 0
	}
	for _, d := range rfcDirections {
		w[codecSecondsKey(store, d)] = 0
	}
	return w
}

// codecDiff is diff over got without codec_seconds' sums, whose values are
// times the test does not fix.
func codecDiff(t *testing.T, what string, got, want map[string]float64) {
	t.Helper()
	for k := range got {
		if strings.HasPrefix(k, "dittofs_codec_seconds_sum{") {
			delete(got, k)
		}
	}
	diff(t, what, got, want)
}

// A new codec recorder exports every failure kind at 0 before any failure,
// with every other codec series, under RFC 4's names and labels.
func TestCodecRecorderExportsEveryKindAtZero(t *testing.T) {
	t.Parallel()
	m := metrics.New("test", "test")
	codecHolder(t, m, "ns-a")
	got, labels := codecScrape(t, m)
	codecDiff(t, "after construction", got, codecWant("ns-a"))

	wantLabels := map[string][]string{
		"dittofs_codec_chunks_verified_total":  {"store"},
		"dittofs_codec_measuring_passes_total": {"store"},
		"dittofs_codec_verify_failures_total":  {"kind", "store"},
		"dittofs_codec_seconds":                {"direction", "store"},
	}
	for name, w := range wantLabels {
		if !slices.Equal(labels[name], w) {
			t.Errorf("%s labels = %v, want %v", name, labels[name], w)
		}
	}
	for name := range labels {
		if _, ok := wantLabels[name]; !ok {
			t.Errorf("%s exported, want no codec_ series RFC 4 §4.12 does not name", name)
		}
	}
}

// freeCPU is the codec's CPU as a load: it grants at once and keeps nothing.
type freeCPU struct{}

func (freeCPU) Acquire(context.Context) (func(), error) { return func() {}, nil }

// codecOver is a codec.Store over mem with the empty chain, recording
// through rec, whose Census answers what puts stored.
func codecOver(t *testing.T, mem *memory.Store, rec codec.Recorder) (*codec.Store, transform.Attempt, map[remote.Name][]transform.Encoded) {
	t.Helper()
	c, err := chain.NewChain(t.Context(), nil, keystest.NewMemory(), chain.Deps{
		Logger: slog.New(slog.DiscardHandler), Recorder: noRecorder{}, Encrypts: func(entity.NamespaceID) bool { return false },
	})
	if err != nil {
		t.Fatal(err)
	}
	ns := entity.NamespaceID{15: 1}
	pin, err := c.Pin(t.Context(), ns)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pin.Release)
	census := map[remote.Name][]transform.Encoded{}
	s, err := codec.New(mem, codec.Config{
		Namespace: ns,
		Chain:     c,
		ChunkID:   func(plain []byte) [32]byte { return sha256.Sum256(plain) },
		Name:      blockName,
		Census: func(_ context.Context, name remote.Name) ([]transform.Encoded, error) {
			if e, ok := census[name]; ok {
				return e, nil
			}
			return nil, remote.ErrNotFound
		},
		MaxChunk: 64 << 10,
		Version:  1,
	}, codec.Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, CPU: freeCPU{}})
	if err != nil {
		t.Fatal(err)
	}
	return s, pin, census
}

// A block put and got whole through the codec, then got again with one byte
// of its stored object flipped, lands on the recorder's series as the codec
// reported it: each chunk verified once, one measuring pass, one hash
// failure, one encode and two decodes. The block's bytes under another name
// are one name failure, and a range past its end one malformed failure,
// neither reaching a decode.
func TestCodecRecorderRecordsWhatTheCodecReports(t *testing.T) {
	t.Parallel()
	m := metrics.New("test", "test")
	mem := memory.New(time.Now, remote.ChecksumCRC32C) // a checksummed put measures once
	s, pin, census := codecOver(t, mem, codecHolder(t, m, "ns-a"))

	const n = 4
	cs := make([]remote.Chunk, n)
	ids := make([][32]byte, n)
	for i := range cs {
		b := bytes.Repeat([]byte{byte(i + 1)}, 1000)
		cs[i] = remote.Chunk{Hash: sha256.Sum256(b), Bytes: b}
		ids[i] = cs[i].Hash
	}
	var nonce [16]byte
	name := blockName(nonce, pin.ID(), ids)
	p := s.NewPut(name, nonce, pin, func(yield func(remote.Chunk, error) bool) {
		for _, c := range cs {
			if !yield(c, nil) {
				return
			}
		}
	})
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("Attempt: %v", err)
	}
	ranges, enc := p.Stored()
	census[name] = enc
	if got := readAll(t, s, name); len(got.errs) != 0 || got.chunks != n {
		t.Fatalf("Get of the block put yielded %d chunks and %v, want %d and none", got.chunks, got.errs, n)
	}
	w := codecWant("ns-a")
	w["dittofs_codec_chunks_verified_total{store=ns-a}"] = n
	w["dittofs_codec_measuring_passes_total{store=ns-a}"] = 1
	w[codecSecondsKey("ns-a", "encode")] = 1
	w[codecSecondsKey("ns-a", "decode")] = 1
	got, _ := codecScrape(t, m)
	codecDiff(t, "after a put and a whole get", got, w)

	rc, _, err := mem.Get(t.Context(), name, remote.Range{})
	if err != nil {
		t.Fatal(err)
	}
	obj, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	clean := bytes.Clone(obj)
	last := ranges[n-1].Range
	obj[last.Off+last.Len-1] ^= 1 // inside the last chunk's body
	sum := binary.BigEndian.AppendUint32(nil, crc32.Checksum(obj, crc32.MakeTable(crc32.Castagnoli)))
	if err := mem.Put(t.Context(), name, bytes.NewReader(obj), int64(len(obj)), sum); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, s, name); len(got.errs) != 1 || got.chunks != n-1 {
		t.Fatalf("Get of the flipped block yielded %d chunks and %v, want %d and one error", got.chunks, got.errs, n-1)
	}
	w["dittofs_codec_chunks_verified_total{store=ns-a}"] += n - 1
	w[failKey("ns-a", "hash")] = 1
	w[codecSecondsKey("ns-a", "decode")] = 2
	got, _ = codecScrape(t, m)
	codecDiff(t, "after a get of the flipped block", got, w)

	other := remote.Name{0xff}
	census[other] = enc
	sum = binary.BigEndian.AppendUint32(nil, crc32.Checksum(clean, crc32.MakeTable(crc32.Castagnoli)))
	if err := mem.Put(t.Context(), other, bytes.NewReader(clean), int64(len(clean)), sum); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, s, other); len(got.errs) != 1 || got.chunks != 0 {
		t.Fatalf("Get of the block under another name yielded %d chunks and %v, want none and one error", got.chunks, got.errs)
	}
	past := ranges[0]
	past.Range.Off = int64(len(obj))
	if got := readRange(t, s, name, past); len(got.errs) != 1 || got.chunks != 0 {
		t.Fatalf("Get of a range past the end yielded %d chunks and %v, want none and one error", got.chunks, got.errs)
	}
	w[failKey("ns-a", "name")] = 1
	w[failKey("ns-a", "malformed")] = 1
	got, _ = codecScrape(t, m)
	codecDiff(t, "after a get under another name and one past the end", got, w)
}

// blockName is the test's block name: a hash over its nonce, chain and
// chunk IDs.
func blockName(nonce [16]byte, chainID [32]byte, ids [][32]byte) remote.Name {
	h := sha256.New()
	h.Write(nonce[:])
	h.Write(chainID[:])
	for _, id := range ids {
		h.Write(id[:])
	}
	return remote.Name(h.Sum(nil))
}

type readResult struct {
	chunks int
	errs   []error
}

// readAll gets block name whole through s.
func readAll(t *testing.T, s *codec.Store, name remote.Name) readResult {
	t.Helper()
	return readRange(t, s, name)
}

// readRange gets the chunks want of block name through s, the whole block
// when want is empty.
func readRange(t *testing.T, s *codec.Store, name remote.Name, want ...remote.ChunkRange) (g readResult) {
	t.Helper()
	for _, err := range s.Get(t.Context(), name, want, remote.Meter{}) {
		if err != nil {
			g.errs = append(g.errs, err)
			continue
		}
		g.chunks++
	}
	return g
}

// Recording indexes resolved series: no codec Recorder call allocates (RFC 25
// §2.9).
func TestAllocsCodecRecorder(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	m := metrics.New("test", "test")
	r := codecHolder(t, m, "ns-a")
	for name, f := range map[string]func(){
		"Verified":      func() { r.Verified(3) },
		"MeasuringPass": r.MeasuringPass,
		"VerifyFailed":  func() { r.VerifyFailed("malformed") },
		"Took":          func() { r.Took(remote.DirGet, time.Millisecond) },
	} {
		if n := testing.AllocsPerRun(100, f); n != 0 {
			t.Errorf("%s allocates %v per call, want 0", name, n)
		}
	}
}

// A kind outside RFC 4's set counts under malformed, so the alert sees it; a
// direction outside it, or a count below 1 verified, records nothing and does
// not panic.
func TestCodecRecorderRecordsNothingOutsideItsSets(t *testing.T) {
	t.Parallel()
	m := metrics.New("test", "test")
	r := codecHolder(t, m, "ns-a")
	r.VerifyFailed("checksum")
	r.Took(remote.Direction(0), time.Second)
	r.Took(remote.DirGet+1, time.Second)
	r.Verified(-1) // without Verified's guard this panics: a counter cannot decrease
	w := codecWant("ns-a")
	w[failKey("ns-a", "malformed")] = 1
	got, _ := codecScrape(t, m)
	codecDiff(t, "after calls outside the sets", got, w)
}

// A second holder keeps its series when the first releases, twice; the last
// release deletes every codec series of its store and leaves the other
// store's.
func TestCodecRecorderReleaseDeletesOnlyItsSeries(t *testing.T) {
	t.Parallel()
	m := metrics.New("test", "test")
	_, releaseFirst := newCodecRecorder(m, "ns-a")
	second, releaseSecond := newCodecRecorder(m, "ns-a")
	codecHolder(t, m, "ns-b").VerifyFailed("name")

	releaseFirst()
	releaseFirst()
	second.VerifyFailed("hash")
	w := codecWant("ns-a")
	for k, v := range codecWant("ns-b") {
		w[k] = v
	}
	w[failKey("ns-a", "hash")] = 1
	w[failKey("ns-b", "name")] = 1
	got, _ := codecScrape(t, m)
	codecDiff(t, "after the first holder released twice", got, w)

	releaseSecond()
	w = codecWant("ns-b")
	w[failKey("ns-b", "name")] = 1
	got, _ = codecScrape(t, m)
	codecDiff(t, "after the last holder of ns-a released", got, w)

	again := codecHolder(t, m, "ns-a")
	again.VerifyFailed("hash")
	releaseFirst() // a stale release past the last holder deletes nothing of the rebuilt recorder
	releaseSecond()
	for k, v := range codecWant("ns-a") {
		w[k] = v
	}
	w[failKey("ns-a", "hash")] = 1
	got, _ = codecScrape(t, m)
	codecDiff(t, "after rebuilding ns-a and stale releases", got, w)
}

// alertSelector is a series selector in a PromQL expression: a metric name
// and its optional label matchers.
var alertSelector = regexp.MustCompile(`(dittofs_[a-z_]+)(?:\{([^}]*)\})?`)

// unexported lists each selector of expr, for each of stores, that matches
// no sample of the scrape: the name with its matchers and store set to the
// store.
func unexported(t *testing.T, m *metrics.Metrics, expr string, stores ...string) []string {
	t.Helper()
	samples, _, _ := samplesOf(t, m, "dittofs_")
	var missing []string
	for _, sel := range alertSelector.FindAllStringSubmatch(expr, -1) {
		for _, store := range stores {
			want := []string{"store=" + store}
			if sel[2] != "" {
				for _, mt := range strings.Split(sel[2], ",") {
					k, v, _ := strings.Cut(strings.TrimSpace(mt), "=")
					want = append(want, k+"="+strings.Trim(v, `"`))
				}
			}
			found := false
			for key := range samples {
				name, labels, _ := strings.Cut(key, "{")
				labels = "," + strings.TrimSuffix(labels, "}") + ","
				if name == sel[1] && !slices.ContainsFunc(want, func(kv string) bool { return !strings.Contains(labels, ","+kv+",") }) {
					found = true
					break
				}
			}
			if !found {
				missing = append(missing, fmt.Sprintf("%s{%s}", sel[1], strings.Join(want, ",")))
			}
		}
	}
	return missing
}

// Two namespaces' codec recorders beside the syncer's series for the two
// stores, under the same names: every series and label verifyAlert selects
// is in the scrape under both names, and a planted rename is not. It holds
// series and label names; the label values verifyAlert selects (half="fetch",
// reason="verify") are covered by the decision: marker at verifyAlert.
func TestVerifyAlertSelectsExportedSeries(t *testing.T) {
	t.Parallel()
	m := metrics.New("test", "test")
	stores := []string{"ns-a", "ns-b"}
	var half syncer.Half
	for i, name := range stores {
		codecHolder(t, m, name)
		half.Stores = append(half.Stores, syncer.StoreStats{Store: syncer.StoreID(i + 1), Name: name})
	}
	// ponytail: the snapshot is built as Stats documents it, a store's Name
	// being the name Register got, because the syncer's Register is not built
	// yet and it does not count its verify re-gets. Register the two
	// codec.Stores with the real syncer and read its Stats once Register
	// lands and the syncer counts its verify re-gets.
	m.Registry().MustRegister(SyncerSeries(func() (syncer.Stats, bool) {
		return syncer.Stats{Upload: half, Fetch: half}, true
	}))

	if missing := unexported(t, m, verifyAlert, stores...); len(missing) != 0 {
		t.Errorf("verifyAlert selects %v, which the scrape does not hold", missing)
	}
	planted := strings.Replace(verifyAlert, "dittofs_codec_verify_failures_total", "dittofs_codec_verify_failure_total", 1)
	if missing := unexported(t, m, planted, stores...); len(missing) != len(stores) {
		t.Errorf("a planted rename leaves %v unexported, want its selector under each of %v", missing, stores)
	}
}
