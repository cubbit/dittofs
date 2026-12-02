//go:build unix

package bootstrap

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// A FIFO at node-id, or a symbolic link to one, must be refused: a plain open
// of it waits for a writer, so the start would hang with no error.
func TestNodeIDCopyThatIsAFIFO(t *testing.T) {
	for _, viaLink := range []bool{false, true} {
		name := "a FIFO"
		if viaLink {
			name = "a symbolic link to a FIFO"
		}

		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fifo := filepath.Join(dir, nodeIDName)

			if viaLink {
				target := filepath.Join(t.TempDir(), "fifo")
				if err := syscall.Mkfifo(target, 0o600); err != nil {
					t.Fatal(err)
				}

				if err := os.Symlink(target, fifo); err != nil {
					t.Fatal(err)
				}
			} else if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}

			done := make(chan error, 1)

			go func() {
				_, err := NodeID(bootstrapOf(nodeA, dir))
				done <- err
			}()

			select {
			case err := <-done:
				refused(t, name+" at node-id", err, errCopyUnreadable, dir)
			case <-time.After(10 * time.Second):
				// A writer's open frees the blocked reader so the test can end.
				w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
				if err == nil {
					_ = w.Close()
				}

				t.Fatalf("NodeID on %s at node-id did not return: the open waits for a writer", name)
			}
		})
	}
}

// A symbolic link at node-id to a regular file holding a well-formed copy is
// refused, naming the directory: the link is not followed, so its target is
// never taken as the copy, and the target and the link stay as they were.
func TestNodeIDCopyThatIsALinkToACopy(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "copy")
	link := filepath.Join(dir, nodeIDName)

	if err := os.WriteFile(target, encodeNodeID(nodeA), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	id, err := NodeID(bootstrapOf(entity.NodeID{}, dir))
	if id != (entity.NodeID{}) {
		t.Errorf("NodeID over a link to a copy: got the identity %x, want none", id)
	}

	refused(t, "a link to a copy at node-id", err, errCopyUnreadable, dir, "symbolic link")

	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, encodeNodeID(nodeA)) {
		t.Errorf("the link's target after the refusal: got %x, %v, want it unchanged", got, err)
	}

	if got, err := os.Readlink(link); err != nil || got != target {
		t.Errorf("the link after the refusal: got %q, %v, want %q", got, err, target)
	}
}

// A dangling symbolic link at node-id is not followed, so it is refused as a
// copy that cannot be read, never taken as no copy.
func TestNodeIDCopyThatIsADanglingLink(t *testing.T) {
	dir := t.TempDir()

	if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, nodeIDName)); err != nil {
		t.Fatal(err)
	}

	_, err := NodeID(bootstrapOf(nodeA, dir))
	refused(t, "a dangling link at node-id", err, errCopyUnreadable, dir)
}

// A dangling symbolic link at node-id is refused by the write too, which
// publishes nothing through it: the refusal says nothing is readable there,
// not that another identity is.
func TestWriteCopyOverADanglingLink(t *testing.T) {
	dir := t.TempDir()

	if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, nodeIDName)); err != nil {
		t.Fatal(err)
	}

	_, err := writeCopy(osDir(dir), dir, nodeA)
	refused(t, "a dangling link at node-id", err, errCopyUnreadable, dir)
}
