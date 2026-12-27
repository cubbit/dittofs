package suite

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

func shares(t *testing.T, newFile func(t *testing.T) File) {
	// StatFS answers a share's file ID digest, the same at every call, and
	// zero for the pseudo-root, whose nodes are no share's files.
	t.Run("FileIDHigh", func(t *testing.T) {
		f := newFile(t)

		high := func(h vfs.Handle) uint64 {
			t.Helper()

			info, err := f.StatFS(t.Context(), f.Call, h)
			if err != nil {
				t.Fatalf("StatFS: %v", err)
			}

			return info.FileIDHigh
		}

		first := high(f.H)
		if again := high(f.H); first == 0 || again != first {
			t.Errorf("FileIDHigh of the file's share: %#x, then %#x; want one value, not zero", first, again)
		}

		root, _, err := f.Root(t.Context(), f.Call, vfs.ShareRef{})
		if err != nil {
			t.Fatalf("Root: %v", err)
		}

		if got := high(root); got != 0 {
			t.Errorf("FileIDHigh of the pseudo-root: %#x, want 0", got)
		}
	})
}
