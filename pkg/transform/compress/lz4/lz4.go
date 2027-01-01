// Package lz4 is RFC 5's LZ4 transform (Appendix A): ID 0x0002, of the
// compress stage, registered as "lz4" at init. It exports nothing: a build
// gets it by importing the package for its registration.
package lz4

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/pierrec/lz4/v4"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/compress/internal/body"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

const id transform.ID = 0x0002

// version is the format version of every body Encode writes, and the only
// one Decode reads.
const version = 1

func init() { chain.Register(id, "lz4", build) }

// build is the transform's Factory: settings take with_encryption alone, since
// LZ4 has no level (RFC 5 Appendix A).
func build(_ context.Context, settings map[string]any, _ keys.Provider) (transform.Transform, error) {
	if _, _, err := body.Settings(settings, false); err != nil {
		return nil, fmt.Errorf("lz4: %w", err)
	}

	return lz4T{}, nil
}

// compressors holds the block compressors Encode borrows, since one is not
// safe for concurrent use. Each resets its table on every call, so a reused
// one writes the same block as a new one.
var compressors = sync.Pool{New: func() any { return new(lz4.Compressor) }}

// lz4T is the transform. A body is the header and one LZ4 block: the block
// format carries no length and no checksum, the header gives the length and
// the codec's hash decides (RFC 5 §2.6), so the frame format's would only
// repeat them.
type lz4T struct{}

func (lz4T) ID() transform.ID { return id }

// Version is the format version of every body Encode writes.
//
// decision: a library or encoder change that alters one fixture body is a
// new format version, never a silent change of version 1 (RFC 5 §5.4): the
// fixture rows fail on it, and the bump keeps decoding version 1.
func (lz4T) Version() uint8 { return version }

func (lz4T) Stage() transform.Stage                       { return transform.StageCompress }
func (lz4T) Kinds() []string                              { return nil }
func (lz4T) LengthKey() []byte                            { return nil }
func (lz4T) MaxEncodedLen(n int, _ []keys.MaterialID) int { return n }

// LengthOf is never known: a body's length is known only once the chunk is
// compressed.
//
// decision: a chain with compression encodes every block twice, once to
// measure and once to send, so that no encoded block is held in memory. The
// default chains, none or encryption alone, declare their lengths and encode
// once. Keep the measuring pass's bodies for the send, within the syncer's
// memory bound, when the second compression shows in a put profile.
func (lz4T) LengthOf(int, []keys.MaterialID) (int, bool) { return 0, false }

// Encode writes the header and one block into dst, into no more room than a
// body that saves 1/16 of plain takes, and declines the chunk when the block
// does not fit there. dst must not overlap plain.
func (lz4T) Encode(_ context.Context, _ entity.NamespaceID, _ []keys.MaterialID, dst []byte, _ [32]byte, plain []byte) (transform.Encoded, error) {
	b := body.AppendHeader(dst[:0], version, len(plain))

	room := body.MaxBody(len(plain)) - len(b)
	if room <= 0 {
		return transform.Encoded{}, nil
	}

	b = slices.Grow(b, room)
	c := compressors.Get().(*lz4.Compressor)
	k, err := c.CompressBlock(plain, b[len(b):len(b)+room])
	compressors.Put(c)

	// The library reports a block that outgrows a short destination as an
	// error, or as 0 with none: either way the chunk does not shrink enough.
	if k == 0 || err != nil {
		return transform.Encoded{}, nil
	}

	return transform.Encoded{Body: b[:len(b)+k], Applied: true, Version: version}, nil
}

// Decode checks the header against max, then decodes the block into a buffer
// of exactly the declared length, dst when it holds that much, so no block
// writes past it. Every refusal of the library, and a block decoding to
// fewer bytes, is transform.ErrMalformed, carrying its error as text alone.
func (lz4T) Decode(_ context.Context, _ entity.NamespaceID, dst []byte, _ [32]byte, b []byte, max int, _ keys.Provider) ([]byte, error) {
	_, n, off, err := body.ParseHeader(b, max, version)
	if err != nil {
		return nil, err
	}

	if cap(dst) < n {
		dst = make([]byte, n)
	}

	k, err := lz4.UncompressBlock(b[off:], dst[:n])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", transform.ErrMalformed, err) // the library's errors open with "lz4: "
	}

	if k != n {
		return nil, fmt.Errorf("%w: lz4: a block of %d bytes, short of the declared %d", transform.ErrMalformed, k, n)
	}

	return dst[:n], nil
}
