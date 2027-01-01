// Package zstd is RFC 5's zstd transform (Appendix A): ID 0x0001, of the
// compress stage, registered as "zstd" at init. It exports nothing: a build
// gets it by importing the package for its registration.
package zstd

import (
	"context"
	"fmt"
	"runtime"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/compress/internal/body"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

const id transform.ID = 0x0001

// The format versions of a body. Encode writes version, and Decode reads it
// and v1: both are a header and one zstd frame, so one decoder reads either.
//
// decision: version 2 is version 1's format under the library's encoders that
// changed what the best speed writes, so a level of 10 up writes other bodies
// than version 1 recorded (RFC 5 §5.4). The version enters the chain ID, so
// the upgrade splits dedup once: a chunk stored under version 1 is stored
// again under version 2 rather than matched, at every level.
const (
	v1      = 1
	version = 2
)

// defaultLevel is the level of settings that give none, zstd's own default.
const defaultLevel = 3

func init() { chain.Register(id, "zstd", build) }

// build is the transform's Factory: settings take level and
// with_encryption alone (RFC 5 Appendix A).
func build(_ context.Context, settings map[string]any, _ keys.Provider) (transform.Transform, error) {
	level, given, err := body.Settings(settings, true)
	if err != nil {
		return nil, fmt.Errorf("zstd: %w", err)
	}

	if !given {
		level = defaultLevel
	}

	enc, err := encoders[speedOf(level)]()
	if err != nil {
		return nil, fmt.Errorf("zstd: building the encoder: %w", err)
	}

	dec, err := decoder()
	if err != nil {
		return nil, fmt.Errorf("zstd: building the decoder: %w", err)
	}

	return &zstdT{level: int8(level), enc: enc, dec: dec}, nil
}

// speedOf is the encoder speed that writes level's bodies: zstd's own
// mapping, with level 0 as zstd defines it, its default.
//
// decision: level 0 encodes as level 3, zstd's own convention, but keeps its
// own LengthKey, 0x00, since RFC 5 Appendix A keys the level as given.
//
// ponytail: the levels collapse onto the library's four encoder speeds,
// below 3 the fastest, 3 to 5 the default, 6 to 9 the better and 10 up the
// best, 18 up included though the library maps those to its ultra speed, so two levels of one speed write equal bodies under two chain IDs and
// miss dedup across a change between them. An encoder honouring each level
// replaces it, under a new format version, when the ratio benchmark shows a
// level an operator asks for compressing no better than its neighbour.
func speedOf(level int) zstd.EncoderLevel {
	if level == 0 {
		level = defaultLevel
	}

	// A speed past best, as the library's ultra for 18 up, has no encoder
	// here, and would write bodies the recorded fixtures never held.
	return min(zstd.EncoderLevelFromZstd(level), zstd.SpeedBestCompression)
}

// The codecs are process-wide, since a transform is built per store for its
// decode set, and per configuration, and has no Close to free one: one
// decoder, decoding GOMAXPROCS bodies at once, and one encoder per encoder
// speed, built on first use. Each is built without a reader or writer, so it
// starts no goroutine, and its EncodeAll or DecodeAll is safe for concurrent
// use.
//
// ponytail: each encoder keeps GOMAXPROCS slots it never frees. One slot
// measured about 8 MiB at the fastest speed, 17 MiB at the default, 20 MiB at
// the better and 50 MiB at the best, warmed on a 16 MiB chunk, so a process
// that ever encoded at levels 10 to 22 on every core keeps 50 MiB times
// GOMAXPROCS. Build the encoders with a lower concurrency when that shows in a
// node's memory.
var (
	decoder = sync.OnceValues(func() (*zstd.Decoder, error) {
		return zstd.NewReader(nil, zstd.WithDecoderConcurrency(0), zstd.WithDecodeAllCapLimit(true))
	})

	encoders = map[zstd.EncoderLevel]func() (*zstd.Encoder, error){
		zstd.SpeedFastest:           newEncoder(zstd.SpeedFastest),
		zstd.SpeedDefault:           newEncoder(zstd.SpeedDefault),
		zstd.SpeedBetterCompression: newEncoder(zstd.SpeedBetterCompression),
		zstd.SpeedBestCompression:   newEncoder(zstd.SpeedBestCompression),
	}
)

// newEncoder builds, on its first call, the encoder of speed s: one
// single-segment frame per body, with its content size, and no checksum,
// since the codec's hash decides (RFC 5 §2.6).
func newEncoder(s zstd.EncoderLevel) func() (*zstd.Encoder, error) {
	return sync.OnceValues(func() (*zstd.Encoder, error) {
		return zstd.NewWriter(nil,
			zstd.WithEncoderLevel(s),
			zstd.WithEncoderConcurrency(runtime.GOMAXPROCS(0)),
			zstd.WithSingleSegment(true),
			zstd.WithEncoderCRC(false),
		)
	})
}

// zstdT is the transform built from one configuration.
type zstdT struct {
	level int8 // as given, or defaultLevel
	enc   *zstd.Encoder
	dec   *zstd.Decoder
}

func (*zstdT) ID() transform.ID { return id }

// Version is the format version of every body Encode writes.
//
// decision: a library or encoder change that alters one fixture body is a
// new format version, never a silent change of the current one (RFC 5 §5.4):
// the fixture rows fail on it, and the bump keeps decoding every older one.
func (*zstdT) Version() uint8 { return version }

func (*zstdT) Stage() transform.Stage                       { return transform.StageCompress }
func (*zstdT) Kinds() []string                              { return nil }
func (t *zstdT) LengthKey() []byte                          { return []byte{byte(t.level)} }
func (*zstdT) MaxEncodedLen(n int, _ []keys.MaterialID) int { return n }

// LengthOf is never known: a body's length is known only once the chunk is
// compressed.
//
// decision: a chain with compression encodes every block twice, once to
// measure and once to send, so that no encoded block is held in memory. The
// default chains, none or encryption alone, declare their lengths and encode
// once. Keep the measuring pass's bodies for the send, within the syncer's
// memory bound, when the second compression shows in a put profile.
func (*zstdT) LengthOf(int, []keys.MaterialID) (int, bool) { return 0, false }

// Encode writes the header and one frame into dst, declining the chunk
// unless the body saves at least 1/16 of it. dst must not overlap plain.
//
// ponytail: a chunk that does not compress outgrows dst, whose capacity is
// MaxEncodedLen = n, so the encoder reallocates and copies it, on the
// measuring pass and on the send: about two chunks of garbage per declined
// chunk. Encode into a pooled scratch of the encoder's MaxEncodedSize plus
// the header, copied into dst only when body.Applies, when declined chunks
// show in a put profile.
func (t *zstdT) Encode(_ context.Context, _ entity.NamespaceID, _ []keys.MaterialID, dst []byte, _ [32]byte, plain []byte) (transform.Encoded, error) {
	b := t.enc.EncodeAll(plain, body.AppendHeader(dst[:0], version, len(plain)))
	if !body.Applies(len(plain), len(b)) {
		return transform.Encoded{}, nil
	}

	return transform.Encoded{Body: b, Applied: true, Version: version}, nil
}

// Decode checks the header against max and the frame block by block before
// the decoder runs, then decodes into a buffer of the declared length and
// one block, using dst when it holds that much. Every refusal of the library
// is transform.ErrMalformed, carrying its error as text alone.
//
// decision: the buffer holds one block past the declared length because the
// library checks a block's size only after it has written the block, so a
// dst of exactly n bytes would let a crafted block grow it past n. A dst
// shorter than n plus 128 KiB, as the chain's last step passes, costs one
// allocation per call; size the caller's buffer with that slack when it shows
// in a read profile.
func (t *zstdT) Decode(_ context.Context, _ entity.NamespaceID, dst []byte, _ [32]byte, b []byte, max int, _ keys.Provider) ([]byte, error) {
	_, n, off, err := body.ParseHeader(b, max, v1, version)
	if err != nil {
		return nil, err
	}

	if err := checkFrame(b[off:], n); err != nil {
		return nil, err
	}

	if cap(dst) < n+maxBlock {
		dst = make([]byte, 0, n+maxBlock)
	}

	// The decoder refuses a frame decoding to other than its content size,
	// which checkFrame tied to n.
	out, err := t.dec.DecodeAll(b[off:], dst[:0])
	if err != nil {
		return nil, fmt.Errorf("%w: zstd: %v", transform.ErrMalformed, err)
	}

	return out, nil
}
