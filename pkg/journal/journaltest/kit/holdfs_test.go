package kit

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// createIn creates name over h, closed when t ends.
func createIn(t *testing.T, h *HoldFS, name string) storage.File {
	t.Helper()

	f, err := h.Create(name)
	if err != nil {
		t.Fatalf("Create(%q): %v", name, err)
	}

	t.Cleanup(func() {
		_ = f.Close()
	})

	return f
}

// goWrite writes p at off on another goroutine and delivers its error.
func goWrite(f storage.File, p []byte, off int64) <-chan error {
	done := make(chan error, 1)

	go func() {
		_, err := f.WriteAt(p, off)
		done <- err
	}()

	return done
}

func TestHoldFSHoldsTheFirstMarkedWrite(t *testing.T) {
	dir := t.TempDir()
	h := NewHoldFS(dir)
	seg := createIn(t, h, "seg")
	other := createIn(t, h, "other")
	marker := []byte("held-marker-1")
	held := append([]byte("record "), marker...)

	w := h.Arm(t, marker)
	aside(t, "an unmarked write, made before the marked one", func() error {
		_, err := seg.WriteAt([]byte("before"), 300)
		return err
	})

	first := goWrite(seg, held, 0)

	within(t, w.Reached(), "the first marked write reaching the hold")

	aside(t, "a second marked write, made while the first is held", func() error {
		_, err := seg.WriteAt(held, 100)
		return err
	})
	aside(t, "an unmarked write, made while the first is held", func() error {
		_, err := seg.WriteAt([]byte("writer"), 200)
		return err
	})
	aside(t, "a write to another file, made while the first is held", func() error {
		_, err := other.WriteAt([]byte("elsewhere"), 0)
		return err
	})

	if returned(first) {
		t.Fatal("the first marked write returned while held")
	}

	if on := readStart(t, dir, len(held)); bytes.Equal(on, held) {
		t.Fatalf("the file starts %q while the write is held, want it not written yet", on)
	}

	if got := w.Passed(); got != 2 {
		t.Fatalf(
			"Passed = %d, want 2: the writes to the held file that went through while it was held",
			got,
		)
	}

	w.Release()

	if err := within(t, first, "the released write returning"); err != nil {
		t.Fatalf("the released write: %v", err)
	}

	if on := readStart(t, dir, len(held)); !bytes.Equal(on, held) {
		t.Fatalf("the file starts %q, want the released write's %q", on, held)
	}

	aside(t, "an unmarked write, made after the release", func() error {
		_, err := seg.WriteAt([]byte("after"), 400)
		return err
	})

	if got := w.Passed(); got != 2 {
		t.Fatalf("Passed = %d after the release, want still 2: a later write passed nothing", got)
	}
}

// readStart reads the first n bytes of the file seg under dir.
func readStart(t *testing.T, dir string, n int) []byte {
	t.Helper()

	on, err := os.ReadFile(filepath.Join(dir, "seg"))
	if err != nil {
		t.Fatalf("read the file back: %v", err)
	}

	if len(on) < n {
		t.Fatalf("the file holds %d bytes, want at least %d", len(on), n)
	}

	return on[:n]
}

func TestHoldFSHoldsAWriteToAnOpenedFile(t *testing.T) {
	h := NewHoldFS(t.TempDir())

	f, err := h.Create("seg")
	if err != nil {
		t.Fatalf("Create(seg): %v", err)
	}

	if err := f.Close(); err != nil {
		t.Fatalf("Close(seg): %v", err)
	}

	seg, err := h.Open("seg")
	if err != nil {
		t.Fatalf("Open(seg): %v", err)
	}

	t.Cleanup(func() {
		_ = seg.Close()
	})

	marker := []byte("held-marker-4")
	w := h.Arm(t, marker)
	done := goWrite(seg, marker, 0)

	within(t, w.Reached(), "a marked write to a file opened again reaching the hold")
	w.Release()

	if err := within(t, done, "the released write returning"); err != nil {
		t.Fatalf("the released write: %v", err)
	}
}

func TestHoldFSNeverHoldsTheFormatFile(t *testing.T) {
	h := NewHoldFS(t.TempDir())
	marker := []byte("held-marker-2")
	w := h.Arm(t, marker)

	for _, name := range []string{format.FormatFileName, format.FormatTmpName} {
		f := createIn(t, h, name)
		aside(t, "a marked write to "+name, func() error {
			_, err := f.WriteAt(marker, 0)
			return err
		})
	}

	if returned(w.Reached()) {
		t.Fatal("a write to the format file reached the hold")
	}
}

func TestHoldFSReleasesAtCleanup(t *testing.T) {
	h := NewHoldFS(t.TempDir())
	seg := createIn(t, h, "seg")
	marker := []byte("held-marker-3")

	var done <-chan error

	t.Run("arms and ends", func(t *testing.T) {
		w := h.Arm(t, marker)
		done = goWrite(seg, marker, 0)

		within(t, w.Reached(), "the marked write reaching the hold")
	})

	if err := within(t, done, "the held write returning once the subtest ended"); err != nil {
		t.Fatalf("the held write: %v", err)
	}
}
