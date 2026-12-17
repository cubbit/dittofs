package journal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform/platformtest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestInitAndOpenRefuseNTFSCompression asserts the compression rule where
// the caller meets it: Init refuses a compressed directory and creates no
// file in it, Open refuses it, and Open refuses an uncompressed directory
// holding one compressed segment, each with ErrUnsuitableStorage naming the
// compressed path. Both run the platform's own check, no mount probe given.
func TestInitAndOpenRefuseNTFSCompression(t *testing.T) {
	ctx := context.Background()

	open := func(dir string, id JournalID) error {
		j, err := Open(ctx, dir, Version{}, id, nil, WithClock(kit.NewStopwatchClock()))
		if err == nil {
			_ = j.Close()
		}
		return err
	}

	want := func(t *testing.T, op string, err error, path string) {
		t.Helper()
		if !errors.Is(err, ErrUnsuitableStorage) {
			t.Fatalf("%s: got %v, want ErrUnsuitableStorage", op, err)
		}
		if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "NTFS compression") {
			t.Errorf("%s: got %q, want the message naming %s and NTFS compression", op, err, path)
		}
	}

	t.Run("compressed directory", func(t *testing.T) {
		dir := t.TempDir()
		platformtest.Compress(t, dir, true)

		_, err := Init(ctx, dir, installID)
		want(t, "Init", err, dir)

		names, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(names) != 0 {
			t.Errorf("Init refused %s but left %v in it, want no file", dir, names)
		}

		want(t, "Open", open(dir, JournalID{}), dir)
	})

	t.Run("compressed segment", func(t *testing.T) {
		dir := t.TempDir()

		id, err := initOS(t, dir)
		if err != nil {
			t.Fatalf("Init of %s: %v", dir, err)
		}

		seg := filepath.Join(dir, format.SegmentName(1))
		if err := os.WriteFile(seg, make([]byte, 4096), 0o600); err != nil {
			t.Fatal(err)
		}
		platformtest.Compress(t, seg, false)

		want(t, "Open", open(dir, id), seg)
	})
}
