package nfswire

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// goldenReplies is the bytes of every knfsd reply of the wire package's golden
// files, their comments and spacing dropped. They are a reference server's
// captured bytes, so the reader meets real ones, not only hand-picked cases.
func goldenReplies(t testing.TB) [][]byte {
	t.Helper()

	dir := filepath.Join("..", "..", "nfs", "wire", "testdata", "golden")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var replies [][]byte
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "knfsd-") || !strings.HasSuffix(name, "-reply.hex") {
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}

		var digits strings.Builder
		for line := range strings.SplitSeq(string(data), "\n") {
			line, _, _ = strings.Cut(line, "#")
			digits.WriteString(strings.Join(strings.Fields(line), ""))
		}
		b, err := hex.DecodeString(digits.String())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		replies = append(replies, b)
	}
	if len(replies) == 0 {
		t.Fatalf("no knfsd-*-reply.hex seed under %s", dir)
	}
	return replies
}

// The reads FuzzReader's first input byte picks among, the rest being the
// reader's bytes.
const (
	fuzzOpaque byte = iota
	fuzzFixed
	fuzzUint32
	fuzzUint64
	fuzzReads
)

// FuzzReader holds the reader to what a bounds-checked decoder of a peer's
// bytes owes: no panic on any input, no read past the buffer, and a read that
// succeeds consumes exactly its field. The first input byte picks the read: an
// opaque, which consumes its length word, its bytes and its padding and
// re-encodes to the same length word and data, padding aside (RFC 4506 section
// 4.10); a fixed opaque of the length the next word gives as a signed int, as
// a length word becomes on a 32-bit target, which consumes that length and its
// padding (section 4.9); or an unsigned int or hyper. Seeded with the knfsd
// golden replies under each read and any crasher committed under
// testdata/fuzz/FuzzReader.
func FuzzReader(f *testing.F) {
	for _, seed := range goldenReplies(f) {
		for op := range fuzzReads {
			f.Add(append([]byte{op}, seed...))
		}
	}

	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) == 0 {
			return
		}
		op, in := in[0]%fuzzReads, in[1:]
		r := NewReader(in)
		for r.Len() >= lenWord {
			n := len(in) - r.Len()

			var got []byte
			var want int
			switch op {
			case fuzzOpaque:
				var err error
				if got, err = r.Opaque(); err != nil {
					return
				}
				want = lenWord + padToUnit(len(got))
			case fuzzFixed:
				size := int(int32(binary.BigEndian.Uint32(in[n:])))
				if _, err := r.Uint32(); err != nil {
					return
				}
				var err error
				if got, err = r.Fixed(size); err != nil {
					return
				}
				if len(got) != size {
					t.Fatalf("a fixed opaque of %d bytes read as %d", size, len(got))
				}
				want = lenWord + padToUnit(size)
			case fuzzUint32:
				if _, err := r.Uint32(); err != nil {
					return
				}
				want = lenWord
			default:
				if _, err := r.Uint64(); err != nil {
					return
				}
				want = xdrHyper
			}

			// The read consumed its field, and stays inside the buffer.
			take := len(in) - r.Len() - n
			if take != want {
				t.Fatalf("read %d took %d bytes, want %d", op, take, want)
			}
			if n+take > len(in) {
				t.Fatalf("the read reached %d of %d bytes", n+take, len(in))
			}
			if op != fuzzOpaque {
				continue
			}

			// What it consumed re-encodes to the same length word and data;
			// the input's padding bytes need not be zero.
			var w Writer
			w.Opaque(got)
			frame := in[n : n+take]
			enc := w.Bytes()
			if !bytes.Equal(frame[:lenWord], enc[:lenWord]) {
				t.Fatalf("length word %x, want %x", frame[:lenWord], enc[:lenWord])
			}
			if !bytes.Equal(frame[lenWord:lenWord+len(got)], enc[lenWord:lenWord+len(got)]) {
				t.Fatalf("an opaque read as %x, want %x", got, enc[lenWord:lenWord+len(got)])
			}
		}
	})
}
