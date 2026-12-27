package offload

import (
	"errors"
	"fmt"
	"io"
	"iter"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/remote"
)

// errChunkChanged fails a put whose offered bytes no longer hash to the
// chunk's ID.
var errChunkChanged = errors.New("offload: an offered chunk's bytes no longer match its ID")

// source is a block's put source (RFC 8 §6.3, "The put streams from the
// offer"): each range reads the carried chunks, in block order, from their
// offers' Offered readers, recomputes each chunk's ID under the pass's
// settings as it reads, and fails the put on a mismatch (RFC 3 §3.5). A range
// holds one chunk at a time, in one buffer of Max bytes of its own, however
// large the block, since attempts that overlap range at once. It runs only
// inside the offer's callback, where the offered bytes are readable.
func source(d Deps, p Pass, offers map[journal.FileID]journal.Offer, carried []carver.ChunkInfo) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		buf := make([]byte, p.Settings.Max())
		for _, c := range carried {
			b := buf[:c.Length]
			o, ok := offers[journal.NewFileID(c.File)]
			if !ok { // unreachable: Carve cuts chunks only from the offers
				yield(remote.Chunk{}, fmt.Errorf("offload: chunk [%d, +%d) of file %s, which no offer holds", c.Offset, c.Length, c.File))
				return
			}
			if n, err := o.Offered.ReadAt(b, c.Offset); n < len(b) {
				if err == nil {
					err = io.ErrUnexpectedEOF
				}
				yield(remote.Chunk{}, fmt.Errorf("offload: read chunk [%d, +%d) of file %s: %w", c.Offset, c.Length, c.File, err))
				return
			}
			if d.Carver.ChunkID(p.Settings, b) != c.Hash {
				yield(remote.Chunk{}, fmt.Errorf("%w: [%d, +%d) of file %s", errChunkChanged, c.Offset, c.Length, c.File))
				return
			}
			if !yield(remote.Chunk{Hash: c.Hash, Bytes: b}, nil) {
				return
			}
		}
	}
}

// offersByID is offers by file.
func offersByID(offers []journal.Offer) map[journal.FileID]journal.Offer {
	m := make(map[journal.FileID]journal.Offer, len(offers))
	for _, o := range offers {
		m[o.ID] = o
	}
	return m
}
