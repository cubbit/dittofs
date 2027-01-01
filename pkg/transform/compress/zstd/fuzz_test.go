package zstd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/compress/internal/body"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/transformtest"
)

// FuzzZstdDecode fuzzes Decode through transformtest.FuzzDecode, from its
// seeds and from the crafted bodies under testdata/fuzz, with every output
// it accepts checked against its header's declared length. Plain go test
// runs every seed.
func FuzzZstdDecode(f *testing.F) {
	// decision: the leak check runs on the seed corpus only, since under
	// -fuzz the fuzzing engine keeps a signal goroutine of its own running.
	if flag.Lookup("test.fuzz").Value.String() == "" {
		prof.Watch(f, prof.Options{})
	}

	s := subject()
	s.Factory = declaredFactory
	transformtest.FuzzDecode(f, s)
}

// declaredFactory builds the transform with its Decode checked: an output
// other than the header's declared length is an error none of RFC 5 §2.7's,
// which the fuzzer reports.
func declaredFactory(ctx context.Context, settings map[string]any, m keys.Provider) (transform.Transform, error) {
	tr, err := build(ctx, settings, m)
	if err != nil {
		return nil, err
	}

	return declared{tr}, nil
}

type declared struct{ transform.Transform }

func (d declared) Decode(ctx context.Context, ns entity.NamespaceID, dst []byte, hash [32]byte, b []byte, max int, m keys.Provider) ([]byte, error) {
	out, err := d.Transform.Decode(ctx, ns, dst, hash, b, max, m)
	if err != nil {
		return out, err
	}

	if _, n, _, herr := body.ParseHeader(b, max, v1, version); herr != nil || len(out) != n {
		return nil, fmt.Errorf("decoded %d bytes from a header declaring %d (%v)", len(out), n, herr)
	}

	return out, nil
}

// Every crafted seed is refused, by the check it was crafted for: a body
// declaring 64 MiB as ErrTooLarge, every other as ErrMalformed. Catches a
// decoder sized by a body's claim, a frame of a window past the chunk, a
// block overrunning the declared length, a tiny body claiming the chunk
// maximum, a frame followed by anything, and a checksum accepted (RFC 5 Appendix A, Appendix D's D2).
func TestCraftedSeedsAreRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	want := map[string]struct {
		err  error
		text string // a substring of the refusal
	}{
		"declares-64MiB":               {transform.ErrTooLarge, "a declared length of 67108864"},
		"window-2-31":                  {transform.ErrMalformed, "not a single-segment"},
		"content-size-differs":         {transform.ErrMalformed, "under a header declaring 999"},
		"raw-block-past-length":        {transform.ErrMalformed, "raw and RLE blocks of 32 bytes"},
		"rle-block-past-length":        {transform.ErrMalformed, "raw and RLE blocks of 1000 bytes"},
		"compressed-block-past-length": {transform.ErrMalformed, "zstd: frame size exceeded"},
		"blocks-short-of-length":       {transform.ErrMalformed, "short of the declared 524288"},
		"skippable-frame-follows":      {transform.ErrMalformed, "12 bytes follow the zstd frame"},
		"empty-frame-follows":          {transform.ErrMalformed, "9 bytes follow the zstd frame"},
		"checksum":                     {transform.ErrMalformed, "without dictionary or checksum"},
	}

	dir := "testdata/fuzz/FuzzZstdDecode"

	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	seen := 0
	tr := mustBuild(t, map[string]any{})

	for _, file := range files {
		w, ok := want[file.Name()]
		if !ok {
			continue // a crasher the fuzzer found, which plain go test replays
		}
		seen++

		b := seedBody(t, filepath.Join(dir, file.Name()))

		_, err := tr.Decode(t.Context(), ns, nil, [32]byte{}, b, testMax, nil)
		if !errors.Is(err, w.err) || !strings.Contains(err.Error(), w.text) {
			t.Errorf("%s: Decode = %v, want %v containing %q", file.Name(), err, w.err, w.text)
		}
	}

	if seen != len(want) {
		t.Errorf("%d of the %d crafted seeds are under %s", seen, len(want), dir)
	}
}

// seedBody is the body of the fuzz corpus file at path: its seed index line,
// then the body as a Go string.
func seedBody(t *testing.T, path string) []byte {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 || lines[0] != "go test fuzz v1" || !strings.HasPrefix(lines[2], "[]byte(") {
		t.Fatalf("%s is not a corpus file of a seed index and a body", path)
	}

	s, err := strconv.Unquote(strings.TrimSuffix(strings.TrimPrefix(lines[2], "[]byte("), ")"))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}

	return []byte(s)
}
