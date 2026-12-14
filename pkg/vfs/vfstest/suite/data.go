package suite

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// marker is what a read's dst holds before the read. No byte the data cases
// write is the marker, so one among the bytes a read answers is a byte the
// read never wrote: what dst held, which over a pooled buffer is an earlier
// read's.
const marker = 0xA5

func data(t *testing.T, newFile func(t *testing.T) File) {
	// Read writes every byte of dst[:n] it answers, whatever dst held: over
	// a hole between two writes, a hole punched in a write, a hole a
	// truncate left up to the end of file, and up to a lost run and a carved
	// one, a read into a dst all marker answers the file's bytes and none of
	// the marker, and stops before a run it cannot read. Catches a hole left
	// unwritten, and an n counting bytes past where the read stopped.
	t.Run("ReadWritesEveryByteItAnswers", func(t *testing.T) {
		const run = 4 << 10
		a, b, c := bytes.Repeat([]byte{'a'}, run), bytes.Repeat([]byte{'b'}, run), bytes.Repeat([]byte{'c'}, run)
		hole := make([]byte, run)
		for _, row := range []struct {
			name  string
			shape func(t *testing.T, f File)
			want  []byte // the bytes a read of 3 runs from 0 answers
			stops bool   // the read then answers the error of a run it cannot read
		}{
			{"AHoleBetweenWrites", func(t *testing.T, f File) {
				write(t, f, 0, a)
				write(t, f, 2*run, c)
			}, cat(a, hole, c), false},
			{"APunchedHole", func(t *testing.T, f File) {
				write(t, f, 0, cat(a, b, c))
				if _, err := f.Deallocate(t.Context(), f.Call, vfs.Anonymous(f.H), run, run); err != nil {
					t.Fatalf("Deallocate: %v", err)
				}
			}, cat(a, hole, c), false},
			{"TheEndOfFile", func(t *testing.T, f File) {
				write(t, f, 0, a)
				size := vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(2 * run)}
				if _, err := f.SetAttr(t.Context(), f.Call, vfs.Target{H: f.H}, size); err != nil {
					t.Fatalf("SetAttr(size %d): %v", 2*run, err)
				}
			}, cat(a, hole), false},
			{"ALostRun", func(t *testing.T, f File) {
				if f.Lose == nil {
					t.Skip("the service's file cannot be made to lose a run (File.Lose)")
				}
				write(t, f, 0, a)
				write(t, f, run, b)
				write(t, f, 2*run, c)
				f.Lose(t, run, run)
			}, a, true},
			{"ACarvedRun", func(t *testing.T, f File) {
				if f.Carve == nil {
					t.Skip("the service's file cannot be given a carved run (File.Carve)")
				}
				write(t, f, 0, a)
				f.Carve(t, 2*run, run)
			}, cat(a, hole), true},
		} {
			t.Run(row.name, func(t *testing.T) {
				f := newFile(t)
				row.shape(t, f)
				dst := bytes.Repeat([]byte{marker}, 3*run)
				rd, err := f.Read(t.Context(), f.Call, vfs.Anonymous(f.H), 0, dst)
				n := rd.N
				switch {
				case row.stops && err == nil:
					t.Errorf("Read answered %d bytes and no error, want the error of the run it cannot read", n)
				case !row.stops && err != nil:
					t.Fatalf("Read: %v", err)
				}
				if n > len(row.want) || !row.stops && n < len(row.want) {
					t.Fatalf("Read answered %d bytes, want %d", n, len(row.want))
				}
				if i := bytes.IndexByte(dst[:n], marker); i >= 0 {
					t.Fatalf("byte %d of the %d Read answered is the marker, which it never wrote", i, n)
				}
				for i := range dst[:n] {
					if dst[i] != row.want[i] {
						t.Fatalf("byte %d of the %d Read answered is %q, want the file's %q", i, n, dst[i], row.want[i])
					}
				}
			})
		}
	})
}

// write writes p at off of f, unstable.
func write(t *testing.T, f File, off int64, p []byte) {
	t.Helper()
	if _, err := f.Write(t.Context(), f.Call, vfs.Anonymous(f.H), off, p, vfs.Unstable); err != nil {
		t.Fatalf("Write(%d, %d bytes): %v", off, len(p), err)
	}
}

// cat is ps one after another, in a slice of its own.
func cat(ps ...[]byte) []byte { return bytes.Join(ps, nil) }
