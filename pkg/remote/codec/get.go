package codec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// Get reads the chunks named in want, or the whole block when want is empty.
// Ranges adjacent in the block are read with one request, where each follows
// the last in want as in the block, so a caller lists them in block order.
// Each chunk comes back decoded and verified against its own hash (RFC 4 §3.4). A whole-block read
// also recomputes the block's name from the header's nonce, chain ID and index
// and the key scope, and refuses the block when it differs from name (RFC 4
// §3.4, §4.4). m receives the encoded bytes as they arrive (RFC 4 §4.3, §4.4).
//
// A chunk's Bytes is borrowed until the caller's next iteration; a caller that
// keeps them copies them (RFC 3 §1.3).
//
// remote.ErrNotFound means the block is absent or its block record is (Config.Census).
// Either way it says nothing against the store's health: the caller re-resolves
// the chunk, and does not take it for a block the store lost (RFC 4 §4.8,
// RFC 8 §7.7).
//
// A failure of one chunk, its hash or its body, is yielded with that chunk's
// hash and the read goes on to the next; a failure of the block, its header,
// its name, its layout, a request or the transfer, is yielded once, with the
// chunk's hash only when the request was for that chunk alone, and ends the
// read.
func (s *Store) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		g := &get{s: s, ctx: ctx, name: name, m: m, yield: yield}
		defer func() { s.rec.Took(remote.DirGet, g.took) }()

		// ponytail: Get reads one block record per call through this
		// lookup. Upgrade to the census passed in with Get if a read-path
		// profile shows the lookup.
		//
		// decision: a reader with no block record, such as a read at a
		// backup location or one made before a recovery import publishes,
		// has no census source, and Get answers it remote.ErrNotFound (RFC 4
		// §4.3). No such reader exists yet, so no read a census would serve
		// is refused. Give the codec a second census source, or pass the
		// census in with Get, when the first such reader is built.
		census, err := s.cfg.Census(ctx, name)
		if err != nil {
			yield(remote.Chunk{}, err)
			return
		}
		if len(want) == 0 {
			g.whole(census)
			return
		}
		g.ranged(want, census)
	}
}

// get is one call of Get.
type get struct {
	s     *Store
	ctx   context.Context
	name  remote.Name
	m     remote.Meter
	yield func(remote.Chunk, error) bool
	took  time.Duration
	plain []byte // the decode buffer, reused once the caller's iteration moves on
}

// whole reads the block in one request and decodes it.
func (g *get) whole(record []transform.Encoded) {
	rc, _, err := g.s.st.Get(g.ctx, g.name, remote.Range{})
	if err != nil {
		g.yield(remote.Chunk{}, err)
		return
	}
	defer func() { _ = rc.Close() }()
	g.block(&meterReader{r: rc, m: g.m}, record)
}

// block decodes a whole block from r: the header, its name checked before any
// chunk is yielded, its index's layout, then each body in turn, and nothing
// after the last.
func (g *get) block(r io.Reader, record []transform.Encoded) {
	s := g.s
	// decision: an unknown version is ErrCorrupt like any header refusal, as
	// RFC 4 §3.5's gate means no reader meets one unless a newer binary wrote
	// past it, but it is counted and logged under its own kind and its message
	// names the version, so it reads as a version error and not a parse error.
	var head [5]byte
	n, err := io.ReadFull(r, head[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		g.yield(remote.Chunk{}, err)
		return
	}
	if _, ok := MaxHeaderLen(head[4]); n == len(head) && string(head[:4]) == marker && !ok {
		g.fail(remote.Chunk{}, "version", fmt.Errorf("codec: block %x is of format version %d, which this binary does not know: %w", g.name, head[4], remote.ErrCorrupt))
		return
	}
	h, err := parseHeader(io.MultiReader(bytes.NewReader(head[:n]), r), s.alloc)
	if err != nil {
		if !errors.Is(err, remote.ErrCorrupt) {
			g.yield(remote.Chunk{}, err)
			return
		}
		g.fail(remote.Chunk{}, "malformed", err)
		return
	}

	// decision: the name is checked before any body is decoded, since it is
	// a function of the header alone, and a chunk yielded before it would be
	// verified against a hash nobody had authenticated (RFC 4 §3.4).
	if h.name != g.name || s.cfg.Name(h.nonce, h.chain, h.ids()) != g.name {
		g.fail(remote.Chunk{}, "name", fmt.Errorf("codec: block %x's header names another block: %w", g.name, remote.ErrCorrupt))
		return
	}

	// The bodies tile the block from the header's end, each within the
	// chain's bound, so one buffer of the longest is all a body needs.
	at, longest, bound := uint64(h.size()), uint32(0), s.cfg.Chain.MaxDecodeLen(s.cfg.MaxChunk)
	for i, e := range h.index {
		switch {
		case uint64(e.off) != at:
			g.fail(remote.Chunk{}, "malformed", fmt.Errorf("codec: block %x's body %d starts at %d, not at %d where the last ended: %w", g.name, i, e.off, at, remote.ErrCorrupt))
			return
		case int64(e.length) > int64(bound):
			g.fail(remote.Chunk{}, "malformed", fmt.Errorf("codec: block %x's body %d of %d bytes is past the chain's bound of %d: %w", g.name, i, e.length, bound, remote.ErrCorrupt))
			return
		}
		at += uint64(e.length)
		longest = max(longest, e.length)
	}
	listed := headerListed(record, h.census)
	body := s.alloc(int(longest))
	for i, e := range h.index {
		if !g.read(r, remote.Chunk{Hash: e.id}, body[:e.length], fmt.Sprintf("ends inside body %d", i)) || !g.chunk(e.id, body[:e.length], listed) {
			return
		}
	}
	if _, err := io.ReadFull(r, head[:1]); err == nil {
		g.fail(remote.Chunk{}, "malformed", fmt.Errorf("codec: block %x holds bytes past its last body: %w", g.name, remote.ErrCorrupt))
	}
}

// read fills b from r, and reports whether it did. A stream that ends early
// is a block or range shorter than its index says, malformed; any other read
// error is the transfer's, yielded as itself, and ends the read.
func (g *get) read(r io.Reader, c remote.Chunk, b []byte, short string) bool {
	_, err := io.ReadFull(r, b)
	switch {
	case err == nil:
		return true
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		g.fail(c, "malformed", fmt.Errorf("codec: block %x %s: %w", g.name, short, remote.ErrCorrupt))
	default:
		g.yield(c, err)
	}
	return false
}

// headerListed is the census a whole-block read decodes under: the block
// record's entries whose material the header's census also lists, so a body
// naming material either census leaves out is refused by the chain before
// the provider is asked (RFC 4 §3.2, §3.4).
//
// decision: the header's census is checked against a body only through the
// material the body asks for, matched on transform, version, kind, ID and
// fingerprint, since the codec does not parse RFC 5's envelope; a body
// applying a transform that uses no material, absent from the header's
// census, decodes. Check the envelope's transform list against
// the header's census if the chain ever exposes it.
func headerListed(record []transform.Encoded, hc []censusEntry) []transform.Encoded {
	var out []transform.Encoded
	for _, e := range record {
		kept := e
		kept.Material = slices.DeleteFunc(slices.Clone(e.Material), func(m keys.MaterialID) bool {
			return !slices.ContainsFunc(hc, func(c censusEntry) bool {
				return c.transform == uint16(e.ID) && c.version == e.Version && string(c.kind) == m.Kind && string(c.id) == m.ID && c.fingerprint == m.Fingerprint
			})
		})
		if len(kept.Material) > 0 || len(e.Material) == 0 {
			out = append(out, kept)
		}
	}
	return out
}

// ranged reads want, one request per run of ranges adjacent in the block,
// each body decoded without the header.
func (g *get) ranged(want []remote.ChunkRange, record []transform.Encoded) {
	s := g.s
	bound := int64(s.cfg.Chain.MaxDecodeLen(s.cfg.MaxChunk))
	longest := int64(0)
	for i, w := range want {
		switch {
		case w.Range.Off < 0 || w.Range.Len <= 0 || w.Range.Off > math.MaxInt64-w.Range.Len:
			g.yield(remote.Chunk{Hash: w.Hash}, fmt.Errorf("codec: chunk %d's range %+v is empty, negative or past the largest offset: %w", i, w.Range, remote.ErrInvalid))
			return
		case w.Range.Len > bound:
			g.fail(remote.Chunk{Hash: w.Hash}, "malformed", fmt.Errorf("codec: chunk %d's range of %d bytes is past the chain's bound of %d: %w", i, w.Range.Len, bound, remote.ErrCorrupt))
			return
		}
		longest = max(longest, w.Range.Len)
	}
	body := s.alloc(int(longest))
	for len(want) > 0 {
		run := 1
		for run < len(want) && want[run].Range.Off == want[run-1].Range.Off+want[run-1].Range.Len {
			run++
		}
		if !g.run(want[:run], body, record) {
			return
		}
		want = want[run:]
	}
}

// run reads one run of adjacent ranges with one request, and reports whether
// the read goes on.
func (g *get) run(want []remote.ChunkRange, body []byte, record []transform.Encoded) bool {
	last := want[len(want)-1].Range
	rng := remote.Range{Off: want[0].Range.Off, Len: last.Off + last.Len - want[0].Range.Off}
	c := remote.Chunk{}
	if len(want) == 1 {
		c.Hash = want[0].Hash
	}
	rc, _, err := g.s.st.Get(g.ctx, g.name, rng)
	if err != nil {
		// decision: the ranges were checked above, so a store's ErrInvalid is
		// taken for a recorded range past the stored block's end (RFC 4 §4.4),
		// though a store answers ErrInvalid to other misuse, a call after
		// Close among them. Map only a past-end refusal if the store contract
		// ever names one apart.
		if errors.Is(err, remote.ErrInvalid) {
			g.fail(c, "malformed", fmt.Errorf("codec: block %x, range %+v: %v: %w", g.name, rng, err, remote.ErrMalformed))
			return false
		}
		g.yield(c, err)
		return false
	}
	defer func() { _ = rc.Close() }()
	return g.bodies(&meterReader{r: rc, m: g.m}, want, body, record)
}

// bodies decodes each of want's bodies from r in turn, the run's bytes from
// its first range's offset, without the header, and reports whether the read
// goes on.
func (g *get) bodies(r io.Reader, want []remote.ChunkRange, body []byte, record []transform.Encoded) bool {
	for _, w := range want {
		b := body[:w.Range.Len]
		if !g.read(r, remote.Chunk{Hash: w.Hash}, b, fmt.Sprintf("range %+v came back short", w.Range)) || !g.chunk(w.Hash, b, record) {
			return false
		}
	}
	return true
}

// chunk decodes one body under listed, checks it against hash and yields it,
// or yields its failure, and reports whether the read goes on. A material
// error, or the ctx's, is returned as it is and counts as no verification
// failure; any other decode error is the body's, ErrCorrupt (RFC 4 §4.8,
// RFC 5 §2.7).
func (g *get) chunk(hash [32]byte, body []byte, listed []transform.Encoded) bool {
	s := g.s
	start := time.Now()
	plain, err := s.cfg.Chain.Decode(g.ctx, s.cfg.Namespace, g.plain[:0], hash, body, s.cfg.MaxChunk, listed)
	var id [32]byte
	if err == nil {
		id = s.cfg.ChunkID(plain)
	}
	g.took += time.Since(start)

	c := remote.Chunk{Hash: hash}
	switch {
	case g.ctx.Err() != nil:
		g.yield(c, g.ctx.Err())
		return false
	case errors.Is(err, keys.ErrMaterialDestroyed) || errors.Is(err, keys.ErrMaterialUnavailable):
		return g.yield(c, fmt.Errorf("codec: block %x: %w", g.name, err))
	case err != nil:
		return g.fail(c, "malformed", fmt.Errorf("codec: block %x: a body that does not decode: %v: %w", g.name, err, remote.ErrCorrupt))
	case id != hash:
		return g.fail(c, "hash", fmt.Errorf("codec: block %x: a chunk that does not match its hash %x: %w", g.name, hash, remote.ErrCorrupt))
	}
	g.plain = plain
	s.rec.Verified(1)
	c.Bytes = plain
	return g.yield(c, nil)
}

// fail counts and logs a verification failure of kind, then yields err, and
// reports whether the read goes on.
func (g *get) fail(c remote.Chunk, kind string, err error) bool {
	g.s.rec.VerifyFailed(kind)
	g.s.log.Warn("a block failed verification", "block", fmt.Sprintf("%x", g.name), "kind", kind, "err", err)
	return g.yield(c, err)
}

// meterReader passes a get's bytes through, handing each count read to the
// Meter.
type meterReader struct {
	r io.Reader
	m remote.Meter
}

func (r *meterReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 && r.m.Moved != nil {
		r.m.Moved(int64(n))
	}
	return n, err
}
