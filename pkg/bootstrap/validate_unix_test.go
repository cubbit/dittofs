//go:build unix

package bootstrap

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO named as a key file must not hold Validate: a plain open of it
// waits for a writer. As the current local key or a kmip file it refuses as
// no regular file; as a retired file it passes, as one that cannot be read.
func TestValidateKeyFileThatIsAFIFO(t *testing.T) {
	t.Parallel()

	files := keyFiles(t)
	p := kmipPEMs(t)

	for _, tc := range []struct {
		name string
		set  func(b *Bootstrap, fifo string)
		want string
	}{
		{"the current local key", func(b *Bootstrap, fifo string) {
			b.Keys.Protocol.Local.File = fifo
		}, "environment: keys.protocol.local.file: is not a regular file"},
		{"a retired local key", func(b *Bootstrap, fifo string) {
			b.Keys.Protocol.Local.RetiredFiles = []string{fifo}
		}, ""},
		{"a kmip client certificate", func(b *Bootstrap, fifo string) {
			kmipKey(&b.Keys.Protocol, p, "127.0.0.1:1", "k")
			b.Keys.Protocol.KMIP.ClientCert = fifo
		}, "environment: keys.protocol.kmip.client_cert: is not a regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fifo := filepath.Join(t.TempDir(), "fifo")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}

			b := localKeys(handBuilt(), files[0], files[1])
			tc.set(b, fifo)

			done := make(chan string, 1)

			go func() {
				done <- showReal(t, b, nil)
			}()

			select {
			case got := <-done:
				if got != tc.want {
					t.Errorf("a FIFO as %s:\ngot:\n%s\nwant:\n%s", tc.name, got, tc.want)
				}
			case <-time.After(10 * time.Second):
				// A writer's open frees the blocked reader so the test can end.
				w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
				if err == nil {
					_ = w.Close()
				}

				t.Fatalf("Validate on a FIFO as %s did not return: the open waits", tc.name)
			}
		})
	}
}
