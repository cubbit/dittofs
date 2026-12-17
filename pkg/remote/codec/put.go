package codec

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"iter"
	"log/slog"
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
// Bytes from src is borrowed until the Put's next iteration over it, and
// overlapping Attempts range src at once, so each range must yield buffers
// of its own.
func (s *Store) NewPut(name remote.Name, nonce [16]byte, pin transform.Attempt, src iter.Seq2[remote.Chunk, error]) *Put {
	return &Put{s: s, name: name, nonce: nonce, pin: pin, src: src, slot: make(chan struct{}, 1), changed: make(chan struct{})}
}

// Put is one block's put across the syncer's tries (RFC 4 §4.3). It keeps its
// plan, the measured lengths, the checksum and the chunk IDs, across its
// Attempts, so a retry ranges src once, only to send, and a chunk it sends
// whose ID differs from the kept one is remote.ErrInvalid. It drops the plan
// after an Attempt that ends in remote.ErrCorrupt, unless the plan has
// already stored the block, so the next one measures again.
type Put struct {
	s     *Store
	name  remote.Name
	nonce [16]byte
	pin   transform.Attempt
	src   iter.Seq2[remote.Chunk, error]

	// bufs counts the chunk buffers the Put's Attempts' bodies hold.
	bufs atomic.Int32

	// slot is held by the one Attempt that plans: an overlapping Attempt
	// waits for its plan rather than measuring again, and gives up when its
	// ctx ends.
	slot chan struct{}
	// waiting, when set, is called as an Attempt starts to wait for the
	// slot; planning, as a plan starts, measured or not, holding the slot.
	waiting, planning func()

	mu     sync.Mutex
	plan   *plan   // the plan kept across Attempts, nil until one is planned or after a drop
	stored *header // the header of the plan the first put to store the block sent

	// running counts the Attempts under way, and parked those of them whose
	// put stored the block and that wait for the rest in settle. suspect
	// counts the puts that failed with remote.ErrCorrupt, however much of
	// their body the store read, or with another error once their whole body
	// went out, so the service may have stored their bytes unchecked; clean is
	// the largest of that count as it stood when each put that stored the
	// block started, 0 before any did, and stays below suspect while a put
	// counted in suspect failed after the latest of them started: once a put
	// stored the block, the store holds the checked block while clean equals
	// suspect. changed is closed, and replaced, at each change of running or
	// parked.
	running, parked int
	suspect, clean  uint64
	changed         chan struct{}
}

// plan is what an Attempt sends: the header, its index's lengths and offsets
// filled in, the block's size, and the checksum the store takes, nil when it
// takes none. exact says every length was declared, so no transform declined
// a chunk and every chunk sent must be encoded under exactly the census's
// entries; otherwise the census is the union of every chunk's, and each
// chunk's are among them.
type plan struct {
	h     *header
	size  int64
	sum   []byte
	exact bool
	// stored is set, under Put.mu, once a put of this plan returned nil: its
	// bytes reached the store and were checked.
	stored bool
}

// Attempt is one try: it measures when it must, then sends the header and each
// chunk encoded as it goes, in one remote Put, or, on a store that takes no
// checksum, in one more after an overlapping try's failed put (below). It
// calls m.Moved with each count of the block's bytes sent, header and index
// included, and m.Sent once, after the last byte of its first put, so Moved
// counts a put again after Sent; it returns nil only once the block is
// stored. Its method value is the
// attempt the syncer's Upload runs (RFC 4 §4.3, RFC 3 §1.3).
//
// Two Attempts of one Put may overlap, when the syncer retries a slow try
// before the first has returned, and are safe when they do; on a store that
// takes no checksum, one whose put stored the block returns only once the
// others have, putting it again after a put of theirs that may have stored
// other bytes over it (settle). An Attempt whose ctx has ended drops its
// chunk buffers before it returns.
func (p *Put) Attempt(ctx context.Context, m remote.Meter) error {
	s := p.s
	var took time.Duration
	if !writeVersion(s.cfg.Version, s.known) {
		return fmt.Errorf("codec: block format version %d is not one this binary writes: %w", s.cfg.Version, remote.ErrInvalid)
	}

	// Counted from here, so an Attempt still waiting for the plan is one
	// that settle waits for.
	p.mu.Lock()
	p.running++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.running--
		p.signal()
		p.mu.Unlock()
	}()
	buf := make([]byte, 0, p.pin.MaxEncodedLen(s.cfg.MaxChunk))
	pl, err := p.planned(ctx, buf, &took)
	if err != nil {
		return err
	}
	// decision: the time is recorded only once a block is planned, since
	// codec_seconds is one block's encode; an Attempt refused or failed
	// before that records none, its hashing and census encode included.
	// Record it if codec_seconds must also count the CPU a failed plan spent.
	defer func() { s.rec.Took(remote.DirPut, took) }()

	for {
		if err := p.put(ctx, m, pl, buf, &took); err != nil || s.st.Checksum() != remote.ChecksumNone {
			return err
		}
		again, err := p.settle(ctx)
		if !again {
			return err
		}
		m.Sent = nil // Sent is called once per Attempt, after its first put's last byte
	}
}

// put sends pl once, in one remote Put, and records its outcome.
func (p *Put) put(ctx context.Context, m remote.Meter, pl *plan, buf []byte, took *time.Duration) error {
	s := p.s
	p.mu.Lock()
	gen := p.suspect
	p.mu.Unlock()
	body := p.send(ctx, m, pl, buf)
	defer body.close(took) // a store that panics still ends the pull over src
	err := s.st.Put(ctx, p.name, body, pl.size, pl.sum)
	sent := body.close(took)
	if errors.Is(err, remote.ErrCorrupt) {
		// decision: the plan is dropped only while it is, by identity, still
		// the one this Attempt sent, so a slow try failing late cannot drop a
		// plan a later try measured after an earlier drop, and only while no
		// Attempt of it has stored the block: a plan whose bytes the store took
		// and checked is right, so an older try's corruption in
		// transit says nothing against it. Drop it on every ErrCorrupt if a
		// store can report a block stored that it did not check.
		p.mu.Lock()
		if p.plan == pl && !pl.stored {
			p.plan = nil
		}
		p.suspect++
		p.mu.Unlock()
	} else if err != nil && sent == pl.size {
		p.mu.Lock()
		p.suspect++
		p.mu.Unlock()
	}
	if err != nil {
		return err
	}
	if sent != pl.size {
		return fmt.Errorf("codec: the store reported block %x stored after reading %d of its %d bytes: %w", p.name, sent, pl.size, remote.ErrInvalid)
	}

	p.mu.Lock()
	pl.stored = true
	if p.stored == nil {
		p.stored = pl.h
	}
	// Any try's ErrCorrupt before this Attempt marked the plan stored dropped
	// it: keep it again while no other stored plan is held, over a later
	// plan that never stored.
	if p.plan == nil || !p.plan.stored {
		p.plan = pl
	}
	p.clean = max(p.clean, gen) // below suspect when a put failed while this one ran
	p.mu.Unlock()
	return nil
}

// settle holds an Attempt whose put just stored the block, on a store that
// takes no checksum, until every other Attempt of the Put has returned or is
// held here too, and then reports whether to put the block again: when a put
// failed with remote.ErrCorrupt, or with another error once its whole body
// went out, after or while the last put that stored the block ran. Such a store
// compares a digest only after the service stored the body, as the S3 store
// does an ETag, so an older Attempt's corrupt put can land over a block a
// later one stored; no Attempt returns nil while those bytes may stand. A
// store that takes a checksum has the service refuse a corrupt body, which
// then stores nothing, so it is not held. An Attempt whose ctx has ended
// returns the ctx's error, never nil, unless it is cancelled only after it
// passed that check and let go of p.mu: then it returns nil though the next
// try may put corrupt bytes after it, so the syncer takes no nil from a try
// it has cancelled (RFC 3 §1.3).
//
// decision: a failed put that returned before the storing put started is
// taken as applied before it, and only puts that failed before an Attempt
// returned nil are counted: a put the service applies after the client gave
// up on it and after an Attempt returned nil is not, so its corrupt bytes
// can stand, which reads then report corrupt (the S3 store's ETag check says
// the same). An Attempt held here has called Sent, so its wait and any put
// again fall under a syncer bound on the acknowledgement, which can fail it:
// the block is then put again on a later try, an ordinary retry, rather
// than reported stored. Count a put the service applies late too, by
// refusing services that verify only the digest, if one is ever seen
// applying a stale put.
func (p *Put) settle(ctx context.Context) (again bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.parked++
	p.signal()
	for p.parked < p.running && ctx.Err() == nil {
		ch := p.changed
		p.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		p.mu.Lock()
	}
	p.parked--
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return p.clean != p.suspect, nil
}

// signal wakes every Attempt held in settle, under p.mu.
func (p *Put) signal() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// planned is the Put's kept plan, or a new one planned and kept, under the
// slot, so overlapping Attempts plan once. An Attempt whose ctx ends while it
// waits for the slot returns the ctx's error.
func (p *Put) planned(ctx context.Context, buf []byte, took *time.Duration) (*plan, error) {
	if p.waiting != nil {
		p.waiting()
	}
	select {
	case p.slot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-p.slot }()
	p.mu.Lock()
	pl := p.plan
	p.mu.Unlock()
	if pl != nil {
		return pl, nil
	}
	if p.planning != nil {
		p.planning()
	}
	pl, err := p.newPlan(ctx, buf, took)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	// A stored plan put back while this one was measured stays the kept one.
	if p.plan == nil {
		p.plan = pl
	} else {
		pl = p.plan
	}
	p.mu.Unlock()
	return pl, nil
}

// newPlan is the planning pass over src: each chunk held to MaxChunk, hashed
// through ChunkID and checked against its hash, and its body's length taken
// from the pin's declaration. Every chunk from the first whose length is not
// declared on, or every chunk when the store takes a CRC32C, is also encoded,
// under the same CPU token, and its bytes discarded: a measuring pass, keeping
// its length, its CRC32C and its descriptors for the census. Then the count
// and the census are bounded, the name recomputed and checked, and the
// index's offsets laid out; a store taking an MD5 gets a second pass, the
// send itself into the hash. All of it before any byte is sent (RFC 4 §4.3). The header is version
// 1's layout, the one version this codec writes.
//
// decision: the measuring and MD5 passes send nothing, so they report
// nothing to the Attempt's remote.Meter: a try reads as idle while it plans.
// Report progress from them if a stall check on the meter ever times out a
// try that is still planning a large block.
func (p *Put) newPlan(ctx context.Context, buf []byte, took *time.Duration) (*plan, error) {
	s := p.s
	kind := s.st.Checksum()
	if kind > remote.ChecksumMD5 {
		return nil, fmt.Errorf("codec: the store takes checksum kind %d, which the codec does not know: %w", kind, remote.ErrInvalid)
	}
	h := &header{version: s.cfg.Version, name: p.name, nonce: p.nonce, chain: p.pin.ID()}
	declared := true  // every chunk's length is declared
	var bodies uint32 // the bodies' CRC32C so far, when the store takes one
	for c, err := range p.src {
		if err != nil {
			return nil, err
		}
		i := len(h.index)
		switch {
		case i == maxChunks:
			return nil, fmt.Errorf("codec: a block of more than %d chunks: %w", maxChunks, remote.ErrInvalid)
		case len(c.Bytes) > s.cfg.MaxChunk:
			return nil, fmt.Errorf("codec: chunk %d of %d bytes, past the largest chunk of %d: %w", i, len(c.Bytes), s.cfg.MaxChunk, remote.ErrInvalid)
		}
		n, ok := p.pin.LengthOf(len(c.Bytes))
		declared = declared && ok
		// decision: while every length so far is declared and no CRC32C is
		// to be taken, the census is learned by encoding the first chunk once
		// more, since an Attempt lists no descriptors and, with every length
		// declared, no transform declines a chunk, so every chunk is encoded
		// under the same transforms and material; the send pass refuses a
		// chunk whose descriptors differ. From the first undeclared length on
		// every chunk is encoded, a declared one included, since a chunk
		// before it may have been declined. Have the pin list its descriptors
		// if a transform ever declares its length but varies them by chunk.
		encode := i == 0 || !declared || kind == remote.ChecksumCRC32C
		err := s.work(ctx, took, func() error {
			if s.cfg.ChunkID(c.Bytes) != c.Hash {
				return fmt.Errorf("codec: chunk %d's bytes do not match its hash: %w", i, remote.ErrInvalid)
			}
			if !encode {
				return nil
			}
			body, encs, err := p.pin.Encode(ctx, buf, c.Hash, c.Bytes)
			if err != nil {
				return s.encodeErr(ctx, i, err)
			}
			if ok && len(body) != n {
				return fmt.Errorf("codec: chunk %d encoded to %d bytes, not the %d its transforms declared: %w", i, len(body), n, remote.ErrInvalid)
			}
			census, err := s.censusOf(encs)
			if err != nil {
				return err
			}
			if h.census, err = canonical(append(h.census, census...)); err != nil {
				return err
			}
			n = len(body)
			if kind == remote.ChecksumCRC32C {
				bodies = crc32.Update(bodies, crc32.MakeTable(crc32.Castagnoli), body)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		h.index = append(h.index, indexEntry{id: c.Hash, length: uint32(min(n, math.MaxUint32))})
	}
	if len(h.index) == 0 {
		return nil, fmt.Errorf("codec: a block of no chunk: %w", remote.ErrInvalid)
	}
	// Every chunk is encoded under the whole census, or under part of it where
	// a transform declined the chunk, so RFC 4 §3.2's per-chunk bound holds
	// once the census's own does, at any chunk count; it also meets the
	// reader's bound of censusStages per chunk.
	if len(h.census) > censusStages {
		return nil, fmt.Errorf("codec: a census of %d entries, past the %d each chunk carries: %w", len(h.census), censusStages, remote.ErrInvalid)
	}
	if s.cfg.Name(p.nonce, h.chain, h.ids()) != p.name {
		return nil, fmt.Errorf("codec: block name %x does not match its nonce, chain ID and chunks: %w", p.name, remote.ErrInvalid)
	}
	size := int64(h.size())
	for i := range h.index {
		h.index[i].off = uint32(min(size, math.MaxUint32))
		size += int64(h.index[i].length)
	}
	if size > math.MaxUint32 {
		return nil, fmt.Errorf("codec: a block of %d bytes, past the 4 GiB a body offset addresses: %w", size, remote.ErrInvalid)
	}
	pl := &plan{h: h, size: size, exact: declared}
	var err error
	switch kind {
	case remote.ChecksumCRC32C:
		err = s.work(ctx, took, func() error {
			sum := crc32cCombine(crc32c(encodeHeader(nil, h)), bodies, size-int64(h.size()))
			pl.sum = binary.BigEndian.AppendUint32(nil, sum)
			return nil
		})
	case remote.ChecksumMD5:
		pl.sum, err = p.md5Of(ctx, pl, buf, took)
	}
	if err != nil {
		return nil, err
	}
	if !declared || kind != remote.ChecksumNone {
		s.rec.MeasuringPass()
	}
	return pl, nil
}

// md5Of is the MD5 of the block pl plans: a second pass that is the send
// itself, each body hashed under the CPU token that encoded it. The sum
// covers the bytes an Attempt sends because encoding is deterministic (RFC 5
// §2.1), since the Attempt encodes each chunk again; every refusal of the
// send is included.
func (p *Put) md5Of(ctx context.Context, pl *plan, buf []byte, took *time.Duration) ([]byte, error) {
	body := p.send(ctx, remote.Meter{}, pl, buf)
	defer body.close(took) // a transform that panics still ends the pull over src
	body.sum = md5.New()
	_, _ = body.sum.Write(body.pending) // the header; a hash never fails a write
	if _, err := io.Copy(io.Discard, body); err != nil {
		return nil, err
	}
	return body.sum.Sum(nil), nil
}

// ids is the header's chunk IDs, in index order: what the name derives from.
func (h *header) ids() [][32]byte {
	ids := make([][32]byte, len(h.index))
	for i, e := range h.index {
		ids[i] = e.id
	}
	return ids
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
	return canonical(out)
}

// canonical sorts entries into the census's order and folds repeats, refusing
// more distinct entries than a header holds.
func canonical(out []censusEntry) ([]censusEntry, error) {
	slices.SortFunc(out, func(a, b censusEntry) int { return compareCensus(&a, &b) })
	out = slices.CompactFunc(out, func(a, b censusEntry) bool { return compareCensus(&a, &b) == 0 })
	if len(out) > maxCensus {
		return nil, fmt.Errorf("codec: a census of %d distinct entries, past the %d a header holds: %w", len(out), maxCensus, remote.ErrInvalid)
	}
	return out, nil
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
// cannot cure. The cause names the transform at fault, so it is logged here,
// a configuration's fault at Error and a material error at Debug, and the
// error returned carries only its sentinel: nothing above the codec learns
// which transforms a store runs (RFC 4 §4.8, RFC 5 §2.7).
func (s *Store) encodeErr(ctx context.Context, i int, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	kind, level := remote.ErrInvalid, slog.LevelError
	switch {
	case errors.Is(err, keys.ErrMaterialDestroyed):
		kind, level = keys.ErrMaterialDestroyed, slog.LevelDebug
	case errors.Is(err, keys.ErrMaterialUnavailable), errors.Is(err, keys.ErrUnknownMaterial):
		kind, level = keys.ErrMaterialUnavailable, slog.LevelDebug
	}
	s.log.Log(ctx, level, "a chunk did not encode", "chunk", i, "err", err)
	return fmt.Errorf("codec: encoding chunk %d: %w", i, kind)
}

// send is the body of one Attempt's put of pl, pulling src as the store reads
// it, and holding buf until it is closed.
func (p *Put) send(ctx context.Context, m remote.Meter, pl *plan, buf []byte) *sender {
	next, stop := iter.Pull2(p.src)
	p.bufs.Add(1)
	return &sender{p: p, ctx: ctx, m: m, h: pl.h, exact: pl.exact, next: next, stop: stop, buf: buf, pending: encodeHeader(nil, pl.h), size: pl.size}
}

// sender is the body of one Attempt's remote Put: the header, then each chunk
// pulled from src, checked against the plan and encoded as the store reads.
// It is closed when the Attempt's Put returns, dropping its buffer, and a Read
// after that is refused, so a store that reads late gets no byte the Attempt
// has dropped and never reaches src.
type sender struct {
	p     *Put
	ctx   context.Context
	m     remote.Meter
	h     *header
	exact bool      // the plan's: every chunk's descriptors equal the census
	sum   hash.Hash // when set, each body is written into it as it is encoded
	next  func() (remote.Chunk, error, bool)
	stop  func()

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

// fill hashes and encodes the next chunk of src into the buffer, under one
// CPU token, refusing a chunk other than the plan's, bytes that do not match
// their hash, a body of another length than its index entry, or one encoded
// under descriptors other than the plan's census allows. So a src whose ranges
// differ fails the put rather than storing a block its first read refuses.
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
		if s.cfg.ChunkID(c.Bytes) != c.Hash {
			return fmt.Errorf("codec: src yielded chunk %d's bytes changed under its hash: %w", i, remote.ErrInvalid)
		}
		body, encs, err := r.p.pin.Encode(r.ctx, r.buf[:0], c.Hash, c.Bytes)
		if err != nil {
			return s.encodeErr(r.ctx, i, err)
		}
		if len(body) != int(e.length) {
			return fmt.Errorf("codec: chunk %d encoded to %d bytes, not the %d its transforms declared or a measuring pass took: %w", i, len(body), e.length, remote.ErrInvalid)
		}
		census, err := s.censusOf(encs)
		if err != nil {
			return err
		}
		// Each entry is listed, and on an exact plan there are as many: the
		// entries are distinct, so then the sets are equal.
		unlisted := func(x censusEntry) bool {
			return !slices.ContainsFunc(r.h.census, func(h censusEntry) bool { return compareCensus(&h, &x) == 0 })
		}
		if (r.exact && len(census) != len(r.h.census)) || slices.ContainsFunc(census, unlisted) {
			return fmt.Errorf("codec: chunk %d was encoded under other transforms or material than the header's census: %w", i, remote.ErrInvalid)
		}
		if r.sum != nil {
			_, _ = r.sum.Write(body)
		}
		r.pending, r.i = body, i+1
		return nil
	})
}

// close refuses every later Read, ends the pull over src and drops the
// buffers, adds the time spent encoding to took, and returns the bytes sent.
func (r *sender) close(took *time.Duration) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.buf != nil {
		r.stop()
		r.buf, r.pending = nil, nil
		r.p.bufs.Add(-1)
		*took += r.took
	}
	return r.sent
}

// Stored returns each chunk's range in the encoded block and the census the
// header carries, once a put of the block has stored it, as it has once an
// Attempt has returned nil (RFC 4 §4.3). From then on its answer is fixed: an
// Attempt that fails later, an overlapping one included, drops nothing Stored
// returns. The census entries carry a nil Body:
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
