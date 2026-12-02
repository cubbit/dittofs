//go:build integration

package badgerkv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// smallFS names a directory on a small mounted filesystem the test may fill,
// such as a tmpfs mounted with size=1200m: Badger's floor on the options the
// child opens with is about 1.1 GiB, which the filesystem must hold at Open.
const smallFS = "DITTOFS_TEST_SMALLFS"

// childDir hands the child the directory it fills.
const childDir = "BADGERKV_FULLFS_CHILD"

// On a filesystem filled to its last block, every write answers ENOSPC and
// the process lives. The writes run in a child process, so a SIGBUS from
// Badger's mapped log fails this test rather than killing the test binary.
func TestAFullFilesystemAnswersNoSpace(t *testing.T) {
	root := os.Getenv(smallFS)
	if root == "" {
		t.Skipf("set %s to a directory on a small mounted filesystem the test may fill", smallFS)
	}
	dir, err := os.MkdirTemp(root, "badgerkv-full-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	cmd := exec.Command(os.Args[0], "-test.run=^TestFullFilesystemChild$", "-test.v")
	cmd.Env = append(os.Environ(), childDir+"="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the child writing to a full filesystem: %v, want a clean exit\n%s", err, out)
	}
	t.Logf("child:\n%s", out)
}

// TestFullFilesystemChild is the child of TestAFullFilesystemAnswersNoSpace.
func TestFullFilesystemChild(t *testing.T) {
	dir := os.Getenv(childDir)
	if dir == "" {
		t.Skip("run only as TestAFullFilesystemAnswersNoSpace's child")
	}
	s := open(t, Options{Dir: filepath.Join(dir, "store"), MemTableSize: suiteMemTable})
	ballast := filepath.Join(dir, "ballast")
	fill(t, ballast)

	// Every write is tried whatever the one before answered, so a store
	// that lets them reach Badger meets the fault.
	ctx := context.Background()
	const writes = 2000
	wrong, first := 0, error(nil)
	for i := range writes {
		err := s.Update(ctx, func(tx kv.Txn) error {
			return tx.Set(fmt.Appendf(nil, "key-%06d", i), make([]byte, 128))
		})
		if !errors.Is(err, syscall.ENOSPC) {
			if wrong++; wrong == 1 {
				first = fmt.Errorf("write %d: %v", i, err)
			}
		}
	}
	if wrong > 0 {
		t.Errorf("%d of %d writes on a full filesystem answered other than ENOSPC, first %v", wrong, writes, first)
	}

	// Close flushes the memtable into a mapped table, which on a full
	// filesystem faults as the log does, so the room comes back first.
	if err := os.Remove(ballast); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// fill writes path until the filesystem holding it has no block left.
func fill(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, n := range []int{1 << 20, 4 << 10, 512, 1} {
		buf := make([]byte, n)
		for {
			if _, err := f.Write(buf); err != nil {
				if !errors.Is(err, syscall.ENOSPC) {
					t.Fatalf("ballast: %v", err)
				}
				break
			}
		}
	}
	if err := f.Sync(); err != nil && !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("ballast: %v", err)
	}
}
