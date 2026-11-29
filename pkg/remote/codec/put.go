package codec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// NewPut builds the put of block name, minted from nonce and the chain ID of
// pin, the chain the engine pinned for this attempt (RFC 8 §6.6, RFC 5 §3.1);
// the header carries both, and every body is encoded under pin. Each range
// over src yields the block's chunks again from the first; a measuring pass
// and each Attempt start one. Attempt recomputes the name from nonce, pin's
// chain ID, the chunk IDs and the key scope (RFC 4 §3.4) before it sends a
// byte, and a name that differs is remote.ErrInvalid (RFC 4 §4.3). A chunk's
// Bytes from src is borrowed until the Put's next iteration over it.
func (s *Store) NewPut(name remote.Name, nonce [16]byte, pin transform.Attempt, src iter.Seq2[remote.Chunk, error]) *Put {
	return &Put{s: s, name: name, nonce: nonce, pin: pin, src: src}
}

// Put is one block's put across the syncer's tries (RFC 4 §4.3). It keeps the
// measured lengths, the checksum and the chunk IDs across its Attempts, so a
// retry only sends: it recomputes the name from the kept IDs, and a chunk it
// sends whose ID differs from the kept one is remote.ErrInvalid. It drops them
// after an Attempt that ends in remote.ErrCorrupt, so the next one measures
// again.
type Put struct {
	s     *Store
	name  remote.Name
	nonce [16]byte
	pin   transform.Attempt
	src   iter.Seq2[remote.Chunk, error]

	// bufs counts the chunk buffers the Put's Attempts hold.
	bufs atomic.Int32

	mu     sync.Mutex
	stored *header // the header of the first Attempt that returned nil
}

// Attempt is one try: it measures when it must, then sends the header and each
// chunk encoded as it goes, in one remote Put. It calls m.Moved with each count
// of the block's bytes sent, header and index included, and m.Sent after the
// last, and returns nil only once the block is stored. Its method value is the
// attempt the syncer's Upload runs (RFC 4 §4.3, RFC 3 §1.3).
//
// Two Attempts of one Put may overlap, when the syncer retries a slow try
// before the first has returned, and are safe when they do. An Attempt whose
// ctx has ended drops its chunk buffers before it returns.
func (p *Put) Attempt(ctx context.Context, m remote.Meter) error {
	s := p.s
	var took time.Duration
	defer func() { s.rec.Took(remote.DirPut, took) }()

	if !writeVersion(s.cfg.Version, s.known) {
		return fmt.Errorf("codec: block format version %d is not one this binary writes: %w", s.cfg.Version, remote.ErrInvalid)
	}
	if sum := s.st.Checksum(); sum != remote.ChecksumNone {
		return fmt.Errorf("codec: a store taking checksum kind %d needs a measuring pass, which the codec does not run yet: %w", sum, remote.ErrInvalid)
	}

	p.bufs.Add(1)
	defer p.bufs.Add(-1)
	buf := make([]byte, 0, p.pin.MaxEncodedLen(s.cfg.MaxChunk))

	h, size, err := p.plan(ctx, buf, &took)
	if err != nil {
		return err
	}

	next, stop := iter.Pull2(p.src)
	body := &sender{p: p, ctx: ctx, m: m, h: h, next: next, stop: stop, buf: buf, pending: encodeHeader(nil, h), size: size}
	err = s.st.Put(ctx, p.name, body, size, nil)
	took += body.close()
	if err != nil {
		return err
	}

	p.mu.Lock()
	if p.stored == nil {
		p.stored = h
	}
	p.mu.Unlock()
	return nil
}

// plan is the planning pass over src: each chunk held to MaxChunk, hashed
// through ChunkID and checked against its hash, its body's length taken from
// the pin's declaration, and the first encoded to learn the census. Then the
// count is bounded, the name recomputed and checked, and the index's offsets
// laid out. It returns the header and the block's size, before any byte is
// sent (RFC 4 §4.3).
func (p *Put) plan(ctx context.Context, buf []byte, took *time.Duration) (*header, int64, error) {
	s := p.s
	h := &header{version: s.cfg.Version, name: p.name, nonce: p.nonce, chain: p.pin.ID()}
	ids := make([][32]byte, 0, 16)
	for c, err := range p.src {
		if err != nil {
			return nil, 0, err
		}
		i := len(h.index)
		switch {
		case i == maxChunks:
			return nil, 0, fmt.Errorf("codec: a block of more than %d chunks: %w", maxChunks, remote.ErrInvalid)
		case len(c.Bytes) > s.cfg.MaxChunk:
			return nil, 0, fmt.Errorf("codec: chunk %d of %d bytes, past the largest chunk of %d: %w", i, len(c.Bytes), s.cfg.MaxChunk, remote.ErrInvalid)
		}
		var id [32]byte
		if err := s.work(ctx, took, func() error { id = s.cfg.ChunkID(c.Bytes); return nil }); err != nil {
			return nil, 0, err
		}
		if id != c.Hash {
			return nil, 0, fmt.Errorf("codec: chunk %d's bytes do not match its hash: %w", i, remote.ErrInvalid)
		}
		n, ok := p.pin.LengthOf(len(c.Bytes))
		if !ok {
			return nil, 0, fmt.Errorf("codec: chunk %d's encoded length is not declared, so the put needs a measuring pass, which the codec does not run yet: %w", i, remote.ErrInvalid)
		}
		if i == 0 {
			// decision: without a measuring pass the census is learned by
			// encoding the first chunk once more, since an Attempt lists no
			// descriptors and, with every length declared, no transform
			// declines a chunk, so every chunk is encoded under the same
			// transforms and material; the send pass refuses a chunk whose
			// descriptors differ. Have the pin list its descriptors if a
			// transform ever declares its length but varies them by chunk.
			err := s.work(ctx, took, func() error {
				_, encs, err := p.pin.Encode(ctx, buf, c.Hash, c.Bytes)
				if err != nil {
					return encodeErr(ctx, i, err)
				}
				h.census, err = s.censusOf(encs)
				return err
			})
			if err != nil {
				return nil, 0, err
			}
		}
		h.index = append(h.index, indexEntry{id: id, length: uint32(min(n, math.MaxUint32))})
		ids = append(ids, id)
	}
	if len(h.index) == 0 {
		return nil, 0, fmt.Errorf("codec: a block of no chunk: %w", remote.ErrInvalid)
	}
	if s.cfg.Name(p.nonce, h.chain, ids) != p.name {
		return nil, 0, fmt.Errorf("codec: block name %x does not match its nonce, chain ID and chunks: %w", p.name, remote.ErrInvalid)
	}
	size := int64(h.size())
	for i := range h.index {
		h.index[i].off = uint32(min(size, math.MaxUint32))
		size += int64(h.index[i].length)
	}
	if size > math.MaxUint32 {
		return nil, 0, fmt.Errorf("codec: a block of %d bytes, past the 4 GiB a body offset addresses: %w", size, remote.ErrInvalid)
	}
	return h, size, nil
}

// censusOf is the census entries of one chunk's encodes, in the census's
// canonical order and distinct: one per material each applied transform used,
// or one with no material. Material of another namespace than the store's, or
// whose kind or ID a header cannot hold, is refused (RFC 4 §3.2).
func (s *Store) censusOf(encs []transform.Encoded) ([]censusEntry, error) {
	var out []censusEntry
	for _, e := range encs {
		if len(e.Material) == 0 {
			out = append(out, censusEntry{transform: uint16(e.ID), version: e.Version})
			continue
		}
		for _, m := range e.Material {
			switch {
			case m.Namespace != s.cfg.Namespace:
				return nil, fmt.Errorf("codec: transform %#04x used material of namespace %s in a store of namespace %s: %w", e.ID, m.Namespace, s.cfg.Namespace, remote.ErrInvalid)
			case m.Kind == "" || len(m.Kind) > maxKindLen:
				return nil, fmt.Errorf("codec: transform %#04x used material of a %d-byte kind, outside 1 to %d: %w", e.ID, len(m.Kind), maxKindLen, remote.ErrInvalid)
			case len(m.ID) > maxIDLen:
				return nil, fmt.Errorf("codec: transform %#04x used material of a %d-byte ID, past %d: %w", e.ID, len(m.ID), maxIDLen, remote.ErrInvalid)
			}
			out = append(out, censusEntry{transform: uint16(e.ID), version: e.Version, fingerprint: m.Fingerprint, kind: []byte(m.Kind), id: []byte(m.ID)})
		}
	}
	slices.SortFunc(out, func(a, b censusEntry) int { return compareCensus(&a, &b) })
	return slices.CompactFunc(out, func(a, b censusEntry) bool { return compareCensus(&a, &b) == 0 }), nil
}

// work runs fn, one chunk's hash or encode, under the background CPU token,
// returned before the caller's next network write (RFC 24 §6.2), and adds
// fn's time to took.
func (s *Store) work(ctx context.Context, took *time.Duration, fn func() error) error {
	release, err := s.cpu.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	start := time.Now()
	err = fn()
	*took += time.Since(start)
	return err
}

// encodeErr is the put's error for chunk i's Encode failure: a material error
// as itself, unknown material as unavailable, the ctx's error once it has
// ended, and any other remote.ErrInvalid, a configuration's fault a retry
// cannot cure. The cause is carried as text, so no transform's error type is
// reachable through it (RFC 4 §4.8, RFC 5 §2.7).
func encodeErr(ctx context.Context, i int, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	for _, m := range []error{keys.ErrMaterialDestroyed, keys.ErrMaterialUnavailable, keys.ErrUnknownMaterial} {
		if errors.Is(err, m) {
			if m == keys.ErrUnknownMaterial {
				m = keys.ErrMaterialUnavailable
			}
			return fmt.Errorf("codec: encoding chunk %d: %v: %w", i, err, m)
		}
	}
	return fmt.Errorf("codec: encoding chunk %d: %v: %w", i, err, remote.ErrInvalid)
}

// sender is the body of one Attempt's remote Put: the header, then each chunk
// pulled from src, checked against the plan and encoded as the store reads.
// It is closed when the Attempt's Put returns, dropping its buffer, and a Read
// after that is refused, so a store that reads late gets no byte the Attempt
// has dropped and never reaches src.
type sender struct {
	p    *Put
	ctx  context.Context
	m    remote.Meter
	h    *header
	next func() (remote.Chunk, error, bool)
	stop func()

	mu      sync.Mutex
	buf     []byte // the chunk buffer, encoded into; nil once closed
	pending []byte // what the store has yet to read of the header or a body
	i       int    // the next chunk to encode
	sent    int64
	size    int64
	took    time.Duration
}

// Read hands the store the next bytes of the block, encoding the next chunk
// once the last is read.
func (r *sender) Read(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.buf == nil {
		return 0, fmt.Errorf("codec: a read of block %x after its attempt returned: %w", r.p.name, remote.ErrInvalid)
	}
	for len(r.pending) == 0 {
		if r.i == len(r.h.index) {
			return 0, io.EOF
		}
		if err := r.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(b, r.pending)
	r.pending = r.pending[n:]
	r.sent += int64(n)
	if r.m.Moved != nil {
		r.m.Moved(int64(n))
	}
	if r.sent == r.size && r.m.Sent != nil {
		r.m.Sent()
	}
	return n, nil
}

// fill encodes the next chunk of src into the buffer, refusing a chunk other
// than the plan's, a body of another length than its index entry, or one
// encoded under other descriptors than the header's census.
//
// decision: the send pass checks each chunk's hash and length against the
// plan, not its bytes against its hash, trusting src's rule that every range
// yields the same chunks; the planning pass hashed them. Hash each chunk
// again here if a src is ever found to yield other bytes under one hash.
func (r *sender) fill() error {
	c, err, ok := r.next()
	if err != nil {
		return err
	}
	i, s := r.i, r.p.s
	e := r.h.index[i]
	if !ok {
		return fmt.Errorf("codec: src ended at chunk %d of a planned %d: %w", i, len(r.h.index), remote.ErrInvalid)
	}
	if c.Hash != e.id {
		return fmt.Errorf("codec: src yielded another chunk %d than the plan's: %w", i, remote.ErrInvalid)
	}
	return s.work(r.ctx, &r.took, func() error {
		body, encs, err := r.p.pin.Encode(r.ctx, r.buf[:0], c.Hash, c.Bytes)
		if err != nil {
			return encodeErr(r.ctx, i, err)
		}
		if len(body) != int(e.length) {
			return fmt.Errorf("codec: chunk %d encoded to %d bytes, not the %d its transforms declared: %w", i, len(body), e.length, remote.ErrInvalid)
		}
		census, err := s.censusOf(encs)
		if err != nil {
			return err
		}
		if !slices.EqualFunc(census, r.h.census, func(a, b censusEntry) bool { return compareCensus(&a, &b) == 0 }) {
			return fmt.Errorf("codec: chunk %d was encoded under other transforms or material than the header's census: %w", i, remote.ErrInvalid)
		}
		r.pending, r.i = body, i+1
		return nil
	})
}

// close refuses every later Read, ends the pull over src and drops the
// buffers, and returns the time spent encoding.
func (r *sender) close() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stop()
	r.buf, r.pending = nil, nil
	return r.took
}

// Stored returns each chunk's range in the encoded block and the census the
// header carries, once an Attempt has returned nil (RFC 4 §4.3). From then on
// its answer is fixed: an Attempt that fails later, an overlapping one
// included, drops nothing Stored returns. The census entries carry a nil Body:
// the census records what was applied, not the bytes.
func (p *Put) Stored() (ranges []remote.ChunkRange, census []transform.Encoded) {
	p.mu.Lock()
	h := p.stored
	p.mu.Unlock()
	if h == nil {
		return nil, nil
	}
	ranges = make([]remote.ChunkRange, len(h.index))
	for i, e := range h.index {
		ranges[i] = remote.ChunkRange{Hash: e.id, Range: remote.Range{Off: int64(e.off), Len: int64(e.length)}}
	}
	census = make([]transform.Encoded, len(h.census))
	for i, e := range h.census {
		census[i] = transform.Encoded{ID: transform.ID(e.transform), Applied: true, Version: e.version}
		if len(e.kind) > 0 {
			census[i].Material = []keys.MaterialID{{Namespace: p.s.cfg.Namespace, Kind: string(e.kind), ID: string(e.id), Fingerprint: e.fingerprint}}
		}
	}
	return ranges, census
}
