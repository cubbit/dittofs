package codec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// A block of 1, 2 and 1,024 chunks, under the empty chain and under
// encryption, is stored as one object whose header the parser reads back: the
// name, nonce, pin's chain ID, the chunk IDs from src and the census; the
// index's bodies tile the object and each decodes through the chain to its
// chunk; Stored answers the index's ranges and the census, nil before.
func TestPutStoresTheBlockItsHeaderNames(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name   string
		chain  []string
		chunks int
	}{
		{"one chunk, no transform", nil, 1},
		{"two chunks, no transform", nil, 2},
		{"1,024 chunks, no transform", nil, 1024},
		{"two chunks, encrypted", []string{aesGCM}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, tc.chain, nil, nil)
			pin := r.pin(t)
			cs := chunks(tc.chunks, 100)
			name := nameOf(pin, cs)
			p := r.s.NewPut(name, testNonce, pin, seq(cs))
			if ranges, census := p.Stored(); ranges != nil || census != nil {
				t.Errorf("Stored before an Attempt = %v, %v; want nil, nil", ranges, census)
			}

			if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
				t.Fatalf("Attempt: %v", err)
			}

			obj := r.object(t, name)
			h, err := parseHeader(bytes.NewReader(obj), makeBuf)
			if err != nil {
				t.Fatalf("parsing the stored header: %v", err)
			}
			if h.version != 1 || h.name != name || h.nonce != testNonce || h.chain != pin.ID() {
				t.Errorf("header version %d, name %x, nonce %x, chain %x; want 1, %x, %x, %x", h.version, h.name, h.nonce, h.chain, name, testNonce, pin.ID())
			}
			if len(h.index) != len(cs) {
				t.Fatalf("header index of %d entries, want %d", len(h.index), len(cs))
			}

			ranges, census := p.Stored()
			end := int64(h.size())
			for i, e := range h.index {
				if e.id != cs[i].Hash {
					t.Errorf("index entry %d's ID %x, want the chunk's %x", i, e.id, cs[i].Hash)
				}
				if int64(e.off) != end {
					t.Errorf("body %d at %d, want %d, where the last ended", i, e.off, end)
				}
				end = int64(e.off) + int64(e.length)
				want := remote.ChunkRange{Hash: e.id, Range: remote.Range{Off: int64(e.off), Len: int64(e.length)}}
				if ranges[i] != want {
					t.Errorf("Stored range %d = %+v, want the index's %+v", i, ranges[i], want)
				}
				plain, err := r.chain.Decode(t.Context(), testNS, nil, e.id, obj[e.off:end], 64<<10, census)
				if err != nil || !bytes.Equal(plain, cs[i].Bytes) {
					t.Errorf("body %d decodes to %d bytes, %v; want chunk %d", i, len(plain), err, i)
				}
			}
			if end != int64(len(obj)) {
				t.Errorf("the bodies end at %d, the object at %d", end, len(obj))
			}

			var want []transform.Encoded
			if tc.chain != nil {
				id, err := r.keys.Current(t.Context(), testNS, keys.KindDataKey)
				if err != nil {
					t.Fatal(err)
				}
				want = []transform.Encoded{{ID: 0x0010, Applied: true, Version: 1, Material: []keys.MaterialID{id}}}
			}
			if len(h.census) != len(want) || !slicesEqualEncoded(census, want) {
				t.Errorf("header census %d entries and Stored census %+v, want %+v", len(h.census), census, want)
			}
			for _, e := range census {
				if e.Body != nil {
					t.Errorf("Stored census entry %+v carries a body", e)
				}
			}
		})
	}
}

func slicesEqualEncoded(a, b []transform.Encoded) bool {
	return slices.EqualFunc(a, b, func(x, y transform.Encoded) bool {
		return x.ID == y.ID && x.Applied == y.Applied && x.Version == y.Version && slices.Equal(x.Material, y.Material)
	})
}

// The Meter's Moved counts sum to the stored object's length, Sent comes once
// after the last of them, and a zero Meter puts the block too.
func TestPutMeters(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, nil, nil, nil)
	pin := r.pin(t)
	cs := chunks(3, 1000)
	name := nameOf(pin, cs)

	var moved int64
	var order []string
	m := remote.Meter{
		Moved: func(n int64) { moved += n; order = append(order, "moved") },
		Sent:  func() { order = append(order, "sent") },
	}
	if err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), m); err != nil {
		t.Fatalf("Attempt: %v", err)
	}
	if obj := r.object(t, name); moved != int64(len(obj)) {
		t.Errorf("Moved summed to %d, the stored object holds %d", moved, len(obj))
	}
	if i := slices.Index(order, "sent"); i != len(order)-1 || slices.Contains(order[:i], "sent") {
		t.Errorf("meter calls %q, want Sent once, after the last Moved", order)
	}

	if err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Errorf("Attempt with a zero Meter: %v", err)
	}
}

// Every refusal the put makes before sending is remote.ErrInvalid naming what
// failed, and no put reaches the store: a chunk under another's hash, named
// either by the bytes' own IDs or by src's hashes, a wrong name, no chunk,
// 1,025 chunks, a chunk past MaxChunk, and a write version the codec does not
// know, the unset one included.
func TestPutRefusesBeforeSending(t *testing.T) {
	prof.Watch(t, prof.Options{})

	cs := chunks(3, 100)
	underAnother := func() []remote.Chunk {
		bad := slices.Clone(cs)
		bad[1].Hash = cs[2].Hash
		return bad
	}
	for _, tc := range []struct {
		name   string
		known  []uint8
		edit   func(*Config)
		chunks func() []remote.Chunk
		named  []remote.Chunk // the chunks the name is derived from, when not src's
		flip   bool           // put under a name the chunks do not give
		msg    string         // what the refusal names
	}{
		{name: "a chunk under another's hash, named by its bytes", chunks: underAnother, named: cs, msg: "do not match its hash"},
		{name: "a chunk under another's hash, named by src's hashes", chunks: underAnother, msg: "do not match its hash"},
		{name: "a wrong name", flip: true, msg: "does not match its nonce"},
		{name: "no chunk", chunks: func() []remote.Chunk { return nil }, msg: "no chunk"},
		{name: "1,025 chunks", chunks: func() []remote.Chunk { return chunks(1025, 3) }, msg: "more than 1024 chunks"},
		{name: "a chunk past MaxChunk", edit: func(c *Config) { c.MaxChunk = 99 }, msg: "past the largest chunk"},
		{name: "write version 3 of known 1 and 2", known: []uint8{1, 2}, edit: func(c *Config) { c.Version = 3 }, msg: "version 3"},
		{name: "the unset write version", edit: func(c *Config) { c.Version = 0 }, msg: "version 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, nil, tc.known, tc.edit)
			pin := r.pin(t)
			src := cs
			if tc.chunks != nil {
				src = tc.chunks()
			}
			named := src
			if tc.named != nil {
				named = tc.named
			}
			name := nameOf(pin, named)
			if tc.flip {
				name[0] ^= 1
			}

			err := r.s.NewPut(name, testNonce, pin, seq(src)).Attempt(t.Context(), remote.Meter{})
			if !errors.Is(err, remote.ErrInvalid) || !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("Attempt = %v, want remote.ErrInvalid naming %q", err, tc.msg)
			}
			if n := r.mem.Load().Puts[name]; n != 0 {
				t.Errorf("%d puts reached the store, want none", n)
			}
		})
	}
}

// With versions 1 and 2 known, write version 1, below the newest, writes a
// version 1 header.
func TestPutWritesTheWriteVersion(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, nil, []uint8{1, 2}, nil)
	pin := r.pin(t)
	cs := chunks(2, 100)
	name := nameOf(pin, cs)
	if err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("Attempt: %v", err)
	}
	if h, err := parseHeader(bytes.NewReader(r.object(t, name)), makeBuf); err != nil || h.version != 1 {
		t.Errorf("the stored header parses to %+v, %v; want version 1", h, err)
	}
}

// New refuses each missing field and a MaxChunk below 1, naming it; an
// unknown write version is not refused, only logged once at Error.
func TestNewRefusesAMissingField(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		field string
		edit  func(*store, *Config, *Deps)
	}{
		{"store", func(st *store, _ *Config, _ *Deps) { *st = nil }},
		{"Config.Chain", func(_ *store, c *Config, _ *Deps) { c.Chain = nil }},
		{"Config.ChunkID", func(_ *store, c *Config, _ *Deps) { c.ChunkID = nil }},
		{"Config.Name", func(_ *store, c *Config, _ *Deps) { c.Name = nil }},
		{"Config.Census", func(_ *store, c *Config, _ *Deps) { c.Census = nil }},
		{"Config.MaxChunk", func(_ *store, c *Config, _ *Deps) { c.MaxChunk = 0 }},
		{"Deps.Logger", func(_ *store, _ *Config, d *Deps) { d.Logger = nil }},
		{"Deps.Recorder", func(_ *store, _ *Config, d *Deps) { d.Recorder = nil }},
		{"Deps.CPU", func(_ *store, _ *Config, d *Deps) { d.CPU = nil }},
	} {
		r := newRig(t, nil, nil, nil)
		var st store = r.st
		cfg, d := r.s.cfg, Deps{Logger: r.s.log, Recorder: r.rec, CPU: r.s.cpu}
		tc.edit(&st, &cfg, &d)
		got, err := New(st, cfg, d)
		if !errors.Is(err, remote.ErrInvalid) || !strings.Contains(err.Error(), tc.field) {
			t.Errorf("New without %s = %v, %v; want remote.ErrInvalid naming it", tc.field, got, err)
		}
	}

	r := newRig(t, nil, nil, func(c *Config) { c.Version = 9 })
	if lines := r.logLines(); len(lines) != 1 || !strings.Contains(lines[0], "level=ERROR") || !strings.Contains(lines[0], "version=9") || !strings.Contains(lines[0], "known=[1]") {
		t.Errorf("New with write version 9 logged %q, want one Error line naming version 9 and known=[1]", lines)
	}
	if r := newRig(t, nil, nil, nil); len(r.logLines()) != 0 {
		t.Errorf("New with write version 1 logged %q, want nothing", r.logLines())
	}
}

// An Attempt whose ctx is cancelled once the store has read the first body
// returns context.Canceled, stores nothing, holds no chunk buffer once it has
// returned, and its body refuses a read made after it returned, though the
// store had left part of the first body unread.
func TestPutCancelledDropsItsBuffers(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, nil, nil, nil)
	pin := r.pin(t)
	cs := chunks(3, 40<<10) // longer than one read of the store's
	name := nameOf(pin, cs)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.st.cancel, r.st.cancelAfter = cancel, 2 // the header, then part of the first body
	p := r.s.NewPut(name, testNonce, pin, seq(cs))
	if err := p.Attempt(ctx, remote.Meter{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Attempt = %v, want context.Canceled", err)
	}
	if n := p.buffers(); n != 0 {
		t.Errorf("the Put holds %d chunk buffers after the Attempt returned, want 0", n)
	}
	if r.object(t, name) != nil {
		t.Errorf("a cancelled put stored block %x", name)
	}
	if n, err := r.st.last.Read(make([]byte, 1<<10)); n != 0 || !errors.Is(err, remote.ErrInvalid) || !strings.Contains(err.Error(), "after its attempt returned") {
		t.Errorf("a read of the body after the Attempt returned = %d, %v; want 0 bytes and the refusal of a late read", n, err)
	}
}

// The CPU token is taken once per chunk on each pass over src that hashes or
// encodes it, measuring passes included, and once more for a CRC32C's
// combine, and each is released before the store's next read of the body.
func TestPutTakesTheTokenPerChunk(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	const n = 4
	for _, tc := range []struct {
		names []string
		kind  remote.Checksum
		want  int
	}{
		{[]string{aesGCM}, remote.ChecksumNone, 2 * n}, // planning, sending
		{nil, remote.ChecksumCRC32C, 2*n + 1},          // measuring, sending, the combine
		{[]string{zstd}, remote.ChecksumNone, 2 * n},   // measuring, sending
		{[]string{zstd}, remote.ChecksumMD5, 3 * n},    // measuring, the MD5 pass, sending
		{nil, remote.ChecksumMD5, 3 * n},               // planning, the MD5 pass, sending
	} {
		t.Run(fmt.Sprintf("%q in mode %s", tc.names, modeName(tc.kind)), func(t *testing.T) {
			r := newRig(t, tc.names, nil, nil)
			r.mem = memory.New(time.Now, tc.kind)
			r.st.Store = r.mem
			pin := r.pin(t)
			cs := chunks(n, 1000)
			if err := r.s.NewPut(nameOf(pin, cs), testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); err != nil {
				t.Fatalf("Attempt: %v", err)
			}

			ev := r.tr.events()
			held, acquires := false, 0
			for i, e := range ev {
				switch e {
				case "acquire":
					if held {
						t.Fatalf("event %d: a second acquire while the token is held: %q", i, ev)
					}
					held = true
					acquires++
				case "release":
					held = false
				case "read":
					if held {
						t.Fatalf("event %d: the store read the body while the token was held: %q", i, ev)
					}
				}
			}
			if acquires != tc.want {
				t.Errorf("%d acquires, want %d", acquires, tc.want)
			}
		})
	}
}

// faultyPin is a fault around a real pin: from Encode call failAt on it
// returns err in place of the pin's answer, lies about every length by
// lengthOff, from call 2 on about every census's version by versionOff, or
// drops the census when dropped, adds extra to every Encode's descriptors,
// and declares the length declare holds for a chunk of that many bytes.
type faultyPin struct {
	transform.Attempt
	declare    map[int]int
	failAt     int
	err        error
	lengthOff  int
	versionOff uint8
	extra      []transform.Encoded
	dropped    bool
	calls      int
}

func (f *faultyPin) LengthOf(n int) (int, bool) {
	if l, ok := f.declare[n]; ok {
		return l, true
	}
	l, ok := f.Attempt.LengthOf(n)
	return l + f.lengthOff, ok
}

func (f *faultyPin) Encode(ctx context.Context, dst []byte, hash [32]byte, plain []byte) ([]byte, []transform.Encoded, error) {
	f.calls++
	if f.failAt != 0 && f.calls >= f.failAt {
		return nil, nil, f.err
	}
	body, encs, err := f.Attempt.Encode(ctx, dst, hash, plain)
	if f.calls > 1 {
		for i := range encs {
			encs[i].Version += f.versionOff
		}
		if f.dropped {
			encs = encs[:0]
		}
	}
	return body, append(encs, f.extra...), err
}

// An Encode failure, in the planning pass or while sending, is the codec's:
// a material error as itself, unknown material as unavailable, any other
// remote.ErrInvalid wrapping nothing else; nothing is stored.
func TestPutEncodeFailure(t *testing.T) {
	prof.Watch(t, prof.Options{})

	plain := errors.New("a transform failed")
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"no material error", fmt.Errorf("wrapped: %w", transform.ErrTooLarge), remote.ErrInvalid},
		{"material destroyed", fmt.Errorf("aesgcm: %w", keys.ErrMaterialDestroyed), keys.ErrMaterialDestroyed},
		{"material unavailable", fmt.Errorf("aesgcm: %w", keys.ErrMaterialUnavailable), keys.ErrMaterialUnavailable},
		{"unknown material", fmt.Errorf("aesgcm: %w", keys.ErrUnknownMaterial), keys.ErrMaterialUnavailable},
		{"a plain error", plain, remote.ErrInvalid},
	} {
		for _, failAt := range []int{1, 2} { // the census encode, then the first sent
			t.Run(fmt.Sprintf("%s on Encode %d", tc.name, failAt), func(t *testing.T) {
				r := newRig(t, nil, nil, nil)
				pin := &faultyPin{Attempt: r.pin(t), failAt: failAt, err: tc.err}
				cs := chunks(2, 100)
				name := nameOf(pin, cs)
				err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{})
				if errors.Unwrap(err) != tc.want {
					t.Errorf("Attempt = %v, want it to wrap %v alone", err, tc.want)
				}
				namesNoTransform(t, "Attempt", err)
				if r.object(t, name) != nil {
					t.Errorf("a put whose encode failed stored block %x", name)
				}
			})
		}
	}
}

// A pin whose body differs from the length it declared, or whose descriptors
// differ by chunk from those the header's census learned, fails the put with
// remote.ErrInvalid and stores nothing, whether the census was learned from
// the first chunk alone or, for a store taking a CRC32C, from every chunk.
func TestPutRefusesABodyOffThePlan(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name string
		pin  func(transform.Attempt) *faultyPin
		msg  string
	}{
		{"a length other than declared", func(a transform.Attempt) *faultyPin { return &faultyPin{Attempt: a, lengthOff: 1} }, "not the 145 its transforms declared"},
		{"descriptors other than the census", func(a transform.Attempt) *faultyPin { return &faultyPin{Attempt: a, versionOff: 1} }, "other transforms or material"},
		{"fewer descriptors than the census", func(a transform.Attempt) *faultyPin { return &faultyPin{Attempt: a, dropped: true} }, "other transforms or material"},
	} {
		for _, kind := range []remote.Checksum{remote.ChecksumNone, remote.ChecksumCRC32C} {
			t.Run(fmt.Sprintf("%s in mode %s", tc.name, modeName(kind)), func(t *testing.T) {
				r := newMeasureRig(t, kind, aesGCM)
				pin := tc.pin(r.pin)
				cs := chunks(2, 100)
				name := nameOf(pin, cs)
				err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{})
				if !errors.Is(err, remote.ErrInvalid) || !strings.Contains(err.Error(), tc.msg) {
					t.Errorf("Attempt = %v, want remote.ErrInvalid naming %q", err, tc.msg)
				}
				if r.st.holds(t, name) {
					t.Errorf("block %x was stored", name)
				}
			})
		}
	}
}

// A src whose second range yields another chunk than its first, or the same
// chunk's hash over changed bytes, fails the Attempt with remote.ErrInvalid,
// the body reader's error, and stores nothing.
func TestPutRefusesASrcThatChanges(t *testing.T) {
	prof.Watch(t, prof.Options{})

	cs := chunks(3, 100)
	flipped := remote.Chunk{Hash: cs[1].Hash, Bytes: bytes.Clone(cs[1].Bytes)}
	flipped.Bytes[0] ^= 1
	for _, tc := range []struct {
		name  string
		later remote.Chunk
		msg   string
	}{
		{"another chunk", chunks(4, 100)[3], "another chunk 1"},
		{"changed bytes under one hash", flipped, "changed under its hash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, nil, nil, nil)
			pin := r.pin(t)
			ranges := 0
			src := func(yield func(remote.Chunk, error) bool) {
				ranges++
				got := cs
				if ranges > 1 {
					got = []remote.Chunk{cs[0], tc.later, cs[2]}
				}
				seq(got)(yield)
			}
			name := nameOf(pin, cs)
			err := r.s.NewPut(name, testNonce, pin, src).Attempt(t.Context(), remote.Meter{})
			if !errors.Is(err, remote.ErrInvalid) || !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("Attempt = %v, want remote.ErrInvalid naming %q", err, tc.msg)
			}
			if r.object(t, name) != nil {
				t.Errorf("a put whose src changed stored block %x", name)
			}
		})
	}
}

// storeFaults wraps the in-memory store's Put: lazy answers nil having read
// nothing, and panicAfter panics once the body has been read that many times,
// faults a store could make.
type storeFaults struct {
	*tap
	lazy       bool
	panicAfter int
}

func (f *storeFaults) Put(ctx context.Context, name remote.Name, body io.Reader, size int64, sum []byte) error {
	if f.lazy {
		return nil
	}
	for range f.panicAfter {
		if _, err := body.Read(make([]byte, 64)); err != nil {
			return err
		}
	}
	panic("the store failed")
}

// A store that answers nil without reading the body fails the Attempt with
// remote.ErrInvalid, and Stored stays empty; one that panics mid-body leaves
// the Put holding no buffer and src's pull ended.
func TestPutDistrustsAStoreThatDidNotRead(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, nil, nil, nil)
	pin := r.pin(t)
	cs := chunks(2, 100)
	cfg, d := r.s.cfg, Deps{Logger: r.s.log, Recorder: r.rec, CPU: r.s.cpu}

	lazy, err := New(&storeFaults{tap: r.st, lazy: true}, cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	p := lazy.NewPut(nameOf(pin, cs), testNonce, pin, seq(cs))
	if err := p.Attempt(t.Context(), remote.Meter{}); !errors.Is(err, remote.ErrInvalid) {
		t.Errorf("Attempt over a store that read nothing = %v, want remote.ErrInvalid", err)
	}
	if ranges, _ := p.Stored(); ranges != nil {
		t.Errorf("Stored = %v after a put the store never read, want nil", ranges)
	}

	panicky, err := New(&storeFaults{tap: r.st, panicAfter: 2}, cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	p = panicky.NewPut(nameOf(pin, cs), testNonce, pin, seq(cs))
	func() {
		defer func() { _ = recover() }()
		_ = p.Attempt(t.Context(), remote.Meter{})
		t.Errorf("Attempt over a panicking store returned")
	}()
	if n := p.buffers(); n != 0 {
		t.Errorf("the Put holds %d chunk buffers after a store panicked, want 0", n)
	}
}

// A src's error is returned as itself, from the planning pass and from the
// send.
func TestPutReturnsTheSrcError(t *testing.T) {
	prof.Watch(t, prof.Options{})

	cs := chunks(2, 100)
	boom := errors.New("the journal failed")
	for _, failOn := range []int{1, 2} {
		r := newRig(t, nil, nil, nil)
		pin := r.pin(t)
		ranges := 0
		src := func(yield func(remote.Chunk, error) bool) {
			ranges++
			if ranges == failOn {
				yield(remote.Chunk{}, boom)
				return
			}
			seq(cs)(yield)
		}
		err := r.s.NewPut(nameOf(pin, cs), testNonce, pin, src).Attempt(t.Context(), remote.Meter{})
		if !errors.Is(err, boom) {
			t.Errorf("src failing on range %d: Attempt = %v, want the src's error", failOn, err)
		}
		// Range 1 is the planning pass, which records no time; range 2 is the send.
		if got := len(r.rec.tooks()); got != failOn-1 {
			t.Errorf("src failing on range %d: %d Took calls, want %d", failOn, got, failOn-1)
		}
	}
}

// One Took(DirPut) is recorded per Attempt that planned a block.
func TestPutRecordsItsTime(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, nil, nil, nil)
	pin := r.pin(t)
	cs := chunks(2, 100)
	p := r.s.NewPut(nameOf(pin, cs), testNonce, pin, seq(cs))
	for range 2 {
		if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
			t.Fatalf("Attempt: %v", err)
		}
	}
	if got := r.rec.tooks(); !slices.Equal(got, []remote.Direction{remote.DirPut, remote.DirPut}) {
		t.Errorf("Took calls %v, want two of DirPut", got)
	}
}

// The census bound counts distinct entries: duplicates fold into one, exactly
// the bound fits, and distinct entries past it are refused.
func TestCensusBoundsDistinctEntries(t *testing.T) {
	r := newRig(t, nil, nil, nil)
	dup := make([]transform.Encoded, maxCensus+1)
	distinct := make([]transform.Encoded, maxCensus+1)
	for i := range distinct {
		distinct[i] = transform.Encoded{ID: transform.ID(i)}
	}
	if got, err := r.s.censusOf(dup); err != nil || len(got) != 1 {
		t.Errorf("censusOf %d equal encodes = %d entries, %v; want 1 entry, nil", len(dup), len(got), err)
	}
	full := append(slices.Clone(distinct[:maxCensus]), distinct[0])
	if got, err := r.s.censusOf(full); err != nil || len(got) != maxCensus {
		t.Errorf("censusOf %d distinct encodes and a duplicate = %d entries, %v; want %d entries, nil", maxCensus, len(got), err, maxCensus)
	}
	if _, err := r.s.censusOf(distinct); !errors.Is(err, remote.ErrInvalid) {
		t.Errorf("censusOf %d distinct encodes: err = %v, want remote.ErrInvalid", len(distinct), err)
	}
}

// A put whose chunks carry three census entries each, four distinct across
// the block, is refused before any byte moves: the header's census is the
// union of its chunks', and only the union's bound keeps it readable.
func TestPutBoundsTheCensusAcrossChunks(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	r := newRig(t, []string{zstd}, nil, nil)
	// zstd declares no length, so every chunk is encoded while planning; from
	// the second encode on, its version moves, so the two chunks differ.
	pin := &faultyPin{Attempt: r.pin(t), versionOff: 1, extra: []transform.Encoded{{ID: 0xff01}, {ID: 0xff02}}}
	cs := chunks(2, 100)
	name := nameOf(pin, cs)
	m := remote.Meter{
		Moved: func(b int64) { t.Errorf("Moved(%d), want no byte moved", b) },
		Sent:  func() { t.Error("Sent, want nothing sent") },
	}
	err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), m)
	if !errors.Is(err, remote.ErrInvalid) || !strings.Contains(err.Error(), "census of 4 distinct entries") {
		t.Errorf("Attempt = %v, want remote.ErrInvalid naming a census of 4 distinct entries", err)
	}
	if r.object(t, name) != nil {
		t.Errorf("block %x stored, want nothing", name)
	}
}

// The put refuses a census past three entries, the per-block bound, at any
// chunk count; it refuses before any byte moves, so it never stores a header
// no read accepts.
func TestPutBoundsTheCensus(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, nil, nil, nil)
	one := chunks(1, 100)
	_, encs, err := r.pin(t).Encode(t.Context(), nil, one[0].Hash, one[0].Bytes)
	if err != nil {
		t.Fatal(err)
	}
	base, err := r.s.censusOf(encs)
	if err != nil {
		t.Fatal(err)
	}
	if len(base) >= maxCensus {
		t.Fatalf("the rig's pin has %d census entries, want fewer than %d to pad", len(base), maxCensus)
	}
	for _, n := range []int{1, 2} {
		cs := chunks(n, 100)
		for _, entries := range []int{maxCensus, maxCensus + 1} {
			r := newRig(t, nil, nil, nil)
			pin := &faultyPin{Attempt: r.pin(t)}
			for i := len(base); i < entries; i++ {
				pin.extra = append(pin.extra, transform.Encoded{ID: transform.ID(0xff00 + i)})
			}
			name := nameOf(pin, cs)
			if entries == maxCensus {
				if err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); err != nil {
					t.Fatalf("%d chunks with %d census entries: Attempt = %v, want nil", n, entries, err)
				}
				if _, err := parseHeader(bytes.NewReader(r.object(t, name)), makeBuf); err != nil {
					t.Errorf("%d chunks with %d census entries: stored header parses to %v, want nil", n, entries, err)
				}
				continue
			}
			m := remote.Meter{
				Moved: func(b int64) {
					t.Errorf("%d chunks with %d census entries: Moved(%d), want no byte moved", n, entries, b)
				},
				Sent: func() { t.Errorf("%d chunks with %d census entries: Sent, want nothing sent", n, entries) },
			}
			if err := r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), m); !errors.Is(err, remote.ErrInvalid) {
				t.Errorf("%d chunks with %d census entries: Attempt = %v, want remote.ErrInvalid", n, entries, err)
			}
			if r.object(t, name) != nil {
				t.Errorf("%d chunks with %d census entries: block %x stored, want nothing", n, entries, name)
			}
		}
	}
}
