package codec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"iter"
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
		r := newRig(t, tc.chain, nil, nil)
		pin := r.pin(t)
		cs := chunks(tc.chunks, 100)
		name := nameOf(pin, cs)
		p := r.s.NewPut(name, testNonce, pin, seq(cs))
		if ranges, census := p.Stored(); ranges != nil || census != nil {
			t.Errorf("%s: Stored before an Attempt = %v, %v; want nil, nil", tc.name, ranges, census)
		}

		if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
			t.Fatalf("%s: Attempt: %v", tc.name, err)
		}

		obj := r.object(t, name)
		h, err := parseHeader(bytes.NewReader(obj), makeBuf)
		if err != nil {
			t.Fatalf("%s: parsing the stored header: %v", tc.name, err)
		}
		if h.version != 1 || h.name != name || h.nonce != testNonce || h.chain != pin.ID() {
			t.Errorf("%s: header version %d, name %x, nonce %x, chain %x; want 1, %x, %x, %x", tc.name, h.version, h.name, h.nonce, h.chain, name, testNonce, pin.ID())
		}
		if len(h.index) != len(cs) {
			t.Fatalf("%s: header index of %d entries, want %d", tc.name, len(h.index), len(cs))
		}

		ranges, census := p.Stored()
		end := int64(h.size())
		for i, e := range h.index {
			if e.id != cs[i].Hash {
				t.Errorf("%s: index entry %d's ID %x, want the chunk's %x", tc.name, i, e.id, cs[i].Hash)
			}
			if int64(e.off) != end {
				t.Errorf("%s: body %d at %d, want %d, where the last ended", tc.name, i, e.off, end)
			}
			end = int64(e.off) + int64(e.length)
			want := remote.ChunkRange{Hash: e.id, Range: remote.Range{Off: int64(e.off), Len: int64(e.length)}}
			if ranges[i] != want {
				t.Errorf("%s: Stored range %d = %+v, want the index's %+v", tc.name, i, ranges[i], want)
			}
			plain, err := r.chain.Decode(t.Context(), testNS, nil, e.id, obj[e.off:end], 64<<10, census)
			if err != nil || !bytes.Equal(plain, cs[i].Bytes) {
				t.Errorf("%s: body %d decodes to %d bytes, %v; want chunk %d", tc.name, i, len(plain), err, i)
			}
		}
		if end != int64(len(obj)) {
			t.Errorf("%s: the bodies end at %d, the object at %d", tc.name, end, len(obj))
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
			t.Errorf("%s: header census %d entries and Stored census %+v, want %+v", tc.name, len(h.census), census, want)
		}
		for _, e := range census {
			if e.Body != nil {
				t.Errorf("%s: Stored census entry %+v carries a body", tc.name, e)
			}
		}
	}
}

func slicesEqualEncoded(a, b []transform.Encoded) bool {
	return slices.EqualFunc(a, b, func(x, y transform.Encoded) bool {
		return x.ID == y.ID && x.Applied == y.Applied && x.Version == y.Version && slices.Equal(x.Material, y.Material) && x.Body == nil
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

// Every refusal the put makes before sending is remote.ErrInvalid, and no put
// reaches the store: a chunk under another's hash, a wrong name, no chunk,
// 1,025 chunks, a chunk past MaxChunk, and a write version the codec does not
// know, the unset one included.
func TestPutRefusesBeforeSending(t *testing.T) {
	prof.Watch(t, prof.Options{})

	cs := chunks(3, 100)
	for _, tc := range []struct {
		name   string
		known  []uint8
		edit   func(*Config)
		chunks func() []remote.Chunk
		wrong  bool // put under a name the chunks do not give
		real   bool // put under the name of cs, the chunks' own bytes
	}{
		{name: "a chunk under another's hash", real: true, chunks: func() []remote.Chunk {
			bad := slices.Clone(cs)
			bad[1].Hash = cs[2].Hash
			return bad
		}},
		{name: "a wrong name", wrong: true},
		{name: "no chunk", chunks: func() []remote.Chunk { return nil }},
		{name: "1,025 chunks", chunks: func() []remote.Chunk { return chunks(1025, 3) }},
		{name: "a chunk past MaxChunk", edit: func(c *Config) { c.MaxChunk = 99 }},
		{name: "write version 3 of known 1 and 2", known: []uint8{1, 2}, edit: func(c *Config) { c.Version = 3 }},
		{name: "the unset write version", edit: func(c *Config) { c.Version = 0 }},
	} {
		r := newRig(t, nil, tc.known, tc.edit)
		pin := r.pin(t)
		src := cs
		if tc.chunks != nil {
			src = tc.chunks()
		}
		name := nameOf(pin, src)
		if tc.real {
			name = nameOf(pin, cs)
		}
		if tc.wrong {
			name[0] ^= 1
		}

		err := r.s.NewPut(name, testNonce, pin, seq(src)).Attempt(t.Context(), remote.Meter{})
		if !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("%s: Attempt = %v, want remote.ErrInvalid", tc.name, err)
		}
		if n := r.mem.Load().Puts[name]; n != 0 {
			t.Errorf("%s: %d puts reached the store, want none", tc.name, n)
		}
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
	if obj := r.object(t, name); len(obj) < 5 || obj[4] != 1 {
		t.Errorf("stored header version byte %v, want 1", obj[4:5])
	}
}

// New refuses each missing field and a MaxChunk below 1, naming it; an
// unknown write version is not refused, only logged once at Error.
func TestNewRefusesAMissingField(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		field string
		edit  func(*memoryStore, *Config, *Deps)
	}{
		{"store", func(st *memoryStore, _ *Config, _ *Deps) { *st = nil }},
		{"Config.Chain", func(_ *memoryStore, c *Config, _ *Deps) { c.Chain = nil }},
		{"Config.ChunkID", func(_ *memoryStore, c *Config, _ *Deps) { c.ChunkID = nil }},
		{"Config.Name", func(_ *memoryStore, c *Config, _ *Deps) { c.Name = nil }},
		{"Config.Census", func(_ *memoryStore, c *Config, _ *Deps) { c.Census = nil }},
		{"Config.MaxChunk", func(_ *memoryStore, c *Config, _ *Deps) { c.MaxChunk = 0 }},
		{"Deps.Logger", func(_ *memoryStore, _ *Config, d *Deps) { d.Logger = nil }},
		{"Deps.Recorder", func(_ *memoryStore, _ *Config, d *Deps) { d.Recorder = nil }},
		{"Deps.CPU", func(_ *memoryStore, _ *Config, d *Deps) { d.CPU = nil }},
	} {
		r := newRig(t, nil, nil, nil)
		st, cfg, d := memoryStore(r.st), r.s.cfg, Deps{Logger: r.s.log, Recorder: r.rec, CPU: r.s.cpu}
		tc.edit(&st, &cfg, &d)
		var s store
		if st != nil {
			s = st
		}
		got, err := New(s, cfg, d)
		if !errors.Is(err, remote.ErrInvalid) || !strings.Contains(err.Error(), tc.field) {
			t.Errorf("New without %s = %v, %v; want remote.ErrInvalid naming it", tc.field, got, err)
		}
	}

	r := newRig(t, nil, nil, func(c *Config) { c.Version = 9 })
	if lines := r.logLines(); len(lines) != 1 || !strings.Contains(lines[0], "level=ERROR") || !strings.Contains(lines[0], "version=9") {
		t.Errorf("New with write version 9 logged %q, want one Error line naming version 9", lines)
	}
	if r := newRig(t, nil, nil, nil); len(r.logLines()) != 0 {
		t.Errorf("New with write version 1 logged %q, want nothing", r.logLines())
	}
}

// memoryStore is the tapped store as New takes it, nil-able for the table.
type memoryStore = *tap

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
	if n, err := r.st.lastBody().Read(make([]byte, 1<<10)); n != 0 || !errors.Is(err, remote.ErrInvalid) {
		t.Errorf("a read of the body after the Attempt returned = %d, %v; want 0 bytes and remote.ErrInvalid", n, err)
	}
}

// The CPU token is taken once per chunk hashed and once per chunk encoded,
// the planning pass's census encode included, and each is released before
// the store's next read of the body.
func TestPutTakesTheTokenPerChunk(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, []string{aesGCM}, nil, nil)
	pin := r.pin(t)
	cs := chunks(4, 1000)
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
	// 4 hashes and the census encode in the planning pass, 4 encodes sending.
	if want := 2*len(cs) + 1; acquires != want {
		t.Errorf("%d acquires, want %d: one per chunk hashed and per chunk encoded", acquires, want)
	}
}

// A transform's Encode failure that is no material error, here aes-gcm's when
// its pinned data key is destroyed after the pin, is remote.ErrInvalid and
// stores nothing; no transform or key error is reachable through it.
func TestPutEncodeFailureIsInvalid(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, []string{aesGCM}, nil, nil)
	pin := r.pin(t)
	id, err := r.keys.Current(t.Context(), testNS, keys.KindDataKey)
	if err != nil {
		t.Fatal(err)
	}
	r.keys.Destroy(id)

	cs := chunks(2, 100)
	name := nameOf(pin, cs)
	err = r.s.NewPut(name, testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{})
	if !errors.Is(err, remote.ErrInvalid) {
		t.Fatalf("Attempt = %v, want remote.ErrInvalid", err)
	}
	for _, e := range []error{transform.ErrMalformed, transform.ErrTooLarge, keys.ErrMaterialDestroyed, keys.ErrMaterialUnavailable, keys.ErrUnknownMaterial} {
		if errors.Is(err, e) {
			t.Errorf("Attempt's error %v reaches %v", err, e)
		}
	}
	if r.mem.Load().Puts[name] != 0 {
		t.Errorf("a put whose encode failed reached the store")
	}
}

// A src whose second range yields another chunk than its first fails the
// Attempt with remote.ErrInvalid, the body reader's error, and stores nothing.
func TestPutRefusesASrcThatChanges(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, nil, nil, nil)
	pin := r.pin(t)
	cs, other := chunks(3, 100), chunks(4, 100)[3]
	ranges := 0
	src := func(yield func(remote.Chunk, error) bool) {
		ranges++
		got := cs
		if ranges > 1 {
			got = []remote.Chunk{cs[0], other, cs[2]}
		}
		seq(got)(yield)
	}
	name := nameOf(pin, cs)
	err := r.s.NewPut(name, testNonce, pin, iter.Seq2[remote.Chunk, error](src)).Attempt(t.Context(), remote.Meter{})
	if !errors.Is(err, remote.ErrInvalid) {
		t.Fatalf("Attempt = %v, want remote.ErrInvalid", err)
	}
	if r.object(t, name) != nil {
		t.Errorf("a put whose src changed stored block %x", name)
	}
}

// A src's error is returned as itself, from the planning pass and from the
// send.
func TestPutReturnsTheSrcError(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newRig(t, nil, nil, nil)
	pin := r.pin(t)
	cs := chunks(2, 100)
	boom := errors.New("the journal failed")
	for _, failOn := range []int{1, 2} {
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
	}
}

// A store that needs a checksum, or a chain whose lengths are not declared,
// needs a measuring pass the codec does not run yet: refused, nothing put.
func TestPutRefusesAMeasuringPass(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, sum := range []remote.Checksum{remote.ChecksumCRC32C, remote.ChecksumMD5} {
		r := newRig(t, nil, nil, nil)
		r.st.Store = memory.New(time.Now, sum)
		pin := r.pin(t)
		cs := chunks(1, 10)
		if err := r.s.NewPut(nameOf(pin, cs), testNonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("checksum kind %d: Attempt = %v, want remote.ErrInvalid", sum, err)
		}
	}
}

// One Took(DirPut) is recorded per Attempt.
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

var _ io.Reader = (*sender)(nil)
