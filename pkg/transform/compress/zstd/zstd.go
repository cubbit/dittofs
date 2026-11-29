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

	if _, err := decoder(); err != nil {
		return nil, fmt.Errorf("zstd: building the decoder: %w", err)
	}

	return &zstdT{level: int8(level), enc: enc}, nil
}

// speedOf is the encoder speed that writes level's bodies: zstd's own
// mapping, with level 0 as zstd defines it, its default.
//
// decision: level 0 encodes as level 3, zstd's own convention, but keeps its
// own LengthKey, 0x00, since RFC 5 Appendix A keys the level given. So
// level: 0 and level: 3 write the same bodies under two chain IDs, and a
// configuration changed from one to the other misses dedup across the change
// alone.
//
// ponytail: the levels collapse onto the library's four encoder speeds,
// below 3 the fastest, 3 to 5 the default, 6 to 9 the better and 10 up the
// best, so two levels of one speed write equal bodies under two chain IDs and
// miss dedup across a change between them. An encoder honouring each level
// replaces it, under a new format version, when the ratio benchmark shows a
// level an operator asks for compressing no better than its neighbour.
func speedOf(level int) zstd.EncoderLevel {
	if level == 0 {
		level = defaultLevel
	}

	return zstd.EncoderLevelFromZstd(level)
}

// The codecs are process-wide, since a transform is built per store for its
// decode set, and per configuration, and has no Close to free one: one
// decoder, decoding GOMAXPROCS bodies at once, and one encoder per encoder
// speed, built on first use. Each is built without a reader or writer, so it
// starts no goroutine, and its EncodeAll or DecodeAll is safe for concurrent
// use.
//
// ponytail: each encoder keeps GOMAXPROCS slots it never frees, and one
// slot of the best speed holds tables of tens of MiB, so a process that ever
// encoded at levels 10 to 22 on every core keeps them all. Build the encoders
// with a lower concurrency when that shows in a node's memory.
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
}

func (*zstdT) ID() transform.ID                             { return id }
func (*zstdT) Version() uint8                               { return body.Version }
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
// unless the body saves at least 1/16 of it.
func (t *zstdT) Encode(_ context.Context, _ entity.NamespaceID, _ []keys.MaterialID, dst []byte, _ [32]byte, plain []byte) (transform.Encoded, error) {
	b := t.enc.EncodeAll(plain, body.AppendHeader(dst[:0], len(plain)))
	if !body.Applies(len(plain), len(b)) {
		return transform.Encoded{}, nil
	}

	return transform.Encoded{Body: b, Applied: true, Version: body.Version}, nil
}

// Decode checks the header against max and the frame block by block before
// the decoder runs, then decodes into a buffer of the declared length and
// one block, at most what a compressed block can overrun before the library
// refuses it, using dst when it holds that much. Every refusal of the library
// is transform.ErrMalformed, carrying its error as text alone.
func (*zstdT) Decode(_ context.Context, _ entity.NamespaceID, dst []byte, _ [32]byte, b []byte, max int, _ keys.Provider) ([]byte, error) {
	n, off, err := body.ParseHeader(b, max)
	if err != nil {
		return nil, err
	}

	if err := checkFrame(b[off:], n); err != nil {
		return nil, err
	}

	if cap(dst) < n+maxBlock {
		dst = make([]byte, 0, n+maxBlock)
	}

	d, err := decoder()
	if err != nil {
		return nil, fmt.Errorf("%w: zstd: the decoder: %v", transform.ErrMalformed, err)
	}

	// The decoder refuses a frame decoding to other than its content size,
	// which checkFrame tied to n.
	out, err := d.DecodeAll(b[off:], dst[:0])
	if err != nil {
		return nil, fmt.Errorf("%w: zstd: %v", transform.ErrMalformed, err)
	}

	return out, nil
}
