package lz4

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

// FuzzLZ4Decode fuzzes Decode through transformtest.FuzzDecode, from its
// seeds and from the crafted bodies under testdata/fuzz, with every output
// it accepts checked against its header's declared length. Plain go test
// runs every seed.
func FuzzLZ4Decode(f *testing.F) {
	// decision: the leak check runs on the seed corpus only, since under
	// -fuzz the fuzzing engine keeps a signal goroutine of its own running.
	if flag.Lookup("test.fuzz").Value.String() == "" {
		prof.Watch(f, prof.Options{})
	}

	transformtest.FuzzDecode(f, subject())
}

// checkedFactory builds the transform with its outputs checked, for the
// conformance suite and the fuzzer: an applied body saving less than 1/16 of
// its input, or a decoded output other than the header's declared length, is
// an error none of RFC 5 §2.7's, which they report.
func checkedFactory(ctx context.Context, settings map[string]any, m keys.Provider) (transform.Transform, error) {
	tr, err := build(ctx, settings, m)
	if err != nil {
		return nil, err
	}

	return checked{tr}, nil
}

type checked struct{ transform.Transform }

func (c checked) Encode(ctx context.Context, ns entity.NamespaceID, pin []keys.MaterialID, dst []byte, hash [32]byte, plain []byte) (transform.Encoded, error) {
	enc, err := c.Transform.Encode(ctx, ns, pin, dst, hash, plain)
	if err == nil && enc.Applied && !body.Applies(len(plain), len(enc.Body)) {
		return transform.Encoded{}, fmt.Errorf("applied a %d-byte body to %d bytes, saving under 1/16", len(enc.Body), len(plain))
	}

	return enc, err
}

func (c checked) Decode(ctx context.Context, ns entity.NamespaceID, dst []byte, hash [32]byte, b []byte, max int, m keys.Provider) ([]byte, error) {
	out, err := c.Transform.Decode(ctx, ns, dst, hash, b, max, m)
	if err != nil {
		return out, err
	}

	if _, n, _, herr := body.ParseHeader(b, max, version); herr != nil || len(out) != n {
		return nil, fmt.Errorf("decoded %d bytes from a header declaring %d (%v)", len(out), n, herr)
	}

	return out, nil
}

// Every crafted seed is refused, by the check it was crafted for: a body
// declaring 64 MiB as ErrTooLarge, every other as ErrMalformed. Catches a
// decoder sized by a body's claim, a match copied past the declared length,
// and a block shorter than the declared length accepted.
func TestCraftedSeedsAreRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	want := map[string]struct {
		err  error
		text string // a substring of the refusal
	}{
		"declares-64MiB":        {transform.ErrTooLarge, "a declared length of 67108864"},
		"matches-past-length":   {transform.ErrMalformed, "lz4: invalid source or destination buffer too short"},
		"block-short-of-length": {transform.ErrMalformed, "a block of 5 bytes, short of the declared 1000"},
	}

	dir := "testdata/fuzz/FuzzLZ4Decode"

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
