package params_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/carver/internal/params"
)

func TestZeroSettingsReadsZero(t *testing.T) {
	var s params.Settings
	if s.Target() != 0 || s.Min() != 0 || s.Max() != 0 {
		t.Fatalf("zero Settings: got Target %d, Min %d, Max %d, want 0, 0, 0", s.Target(), s.Min(), s.Max())
	}
}

// A printed or logged Settings shows its target and none of its chunk-ID key's
// bytes, under every fmt verb, by value or by pointer, and in both slog
// handlers.
func TestSettingsPrintsNoChunkIDKey(t *testing.T) {
	var key [32]byte
	for i := range key {
		key[i] = 0xA5
	}
	s := params.WithChunkIDKey(params.New(1<<20, &[256]uint64{}), key)

	var text, js bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info("settings", "s", s)
	slog.New(slog.NewJSONHandler(&js, nil)).Info("settings", "s", s)
	outputs := map[string]string{"slog text": text.String(), "slog json": js.String()}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		outputs[verb] = fmt.Sprintf(verb, s)
		outputs["&"+verb] = fmt.Sprintf(verb, &s)
	}
	// The hex needles run past 16 digits, longer than any 64-bit address,
	// so the address the key and the table print as never matches one.
	needles := []string{"165 165", "a5a5a5a5a5a5a5a5a5a5", "A5A5A5A5A5A5A5A5A5A5", "a5 a5 a5", "A5 A5 A5", "0xa5, 0xa5", "\\xa5\\xa5", "paWl"}
	for form, out := range outputs {
		if !strings.Contains(out, "1048576") {
			t.Errorf("Settings printed as %s: got %q, want its target 1048576 shown", form, out)
		}
		for _, n := range needles {
			if strings.Contains(out, n) {
				t.Errorf("Settings printed as %s: got %q, want no chunk-ID key bytes (%q)", form, out, n)
			}
		}
	}
	if got := params.ChunkIDKey(s); got != key {
		t.Fatalf("ChunkIDKey: got %x, want %x", got, key)
	}
	// The key is held by pointer, so == compares identity, not the bytes.
	var table [256]uint64
	if a, b := params.WithChunkIDKey(params.New(1<<20, &table), key), params.WithChunkIDKey(params.New(1<<20, &table), key); a == b {
		t.Errorf("two Settings built over the same table and key compare equal, want unequal: == compares the key's pointer")
	}
}
