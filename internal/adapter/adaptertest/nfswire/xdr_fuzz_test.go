package nfswire

import (
	"bytes"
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

// FuzzReader holds the reader to what a bounds-checked decoder of a peer's
// bytes owes: no panic on any input, no read past the buffer, and an opaque
// read that succeeds consumes its length word, its bytes and its padding, and
// re-encodes to the same length word and data, padding aside (RFC 4506 section
// 4.10). Seeded with the knfsd golden replies and any crasher committed under
// testdata/fuzz/FuzzReader.
func FuzzReader(f *testing.F) {
	for _, seed := range goldenReplies(f) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, in []byte) {
		r := NewReader(in)
		for r.Len() >= lenWord {
			n := len(in) - r.Len()

			got, err := r.Opaque()
			if err != nil {
				return
			}

			// The read consumed the length word, the data and the padding,
			// and stays inside the buffer.
			take := len(in) - r.Len() - n
			if want := padToUnit(len(got)) + lenWord; take != want {
				t.Fatalf("an opaque of %d bytes took %d, want %d", len(got), take, want)
			}
			if n+take > len(in) {
				t.Fatalf("the read reached %d of %d bytes", n+take, len(in))
			}

			// What it consumed re-encodes to the same length word and data;
			// the input's padding bytes need not be zero.
			var w Writer
			w.Opaque(got)
			frame := in[n : n+take]
			want := w.Bytes()
			if !bytes.Equal(frame[:lenWord], want[:lenWord]) {
				t.Fatalf("length word %x, want %x", frame[:lenWord], want[:lenWord])
			}
			if !bytes.Equal(frame[lenWord:lenWord+len(got)], want[lenWord:lenWord+len(got)]) {
				t.Fatalf("an opaque read as %x, want %x", got, want[lenWord:lenWord+len(got)])
			}
		}
	})
}
