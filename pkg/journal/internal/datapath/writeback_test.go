package datapath

import (
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// writebackLogFS hands out files that record each writeback hint they take, by
// the file's name.
type writebackLogFS struct {
	storage.FS
	mu    sync.Mutex
	hints []string
}

type writebackLogFile struct {
	storage.File
	fs *writebackLogFS
}

func (f writebackLogFile) StartWriteback() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	f.fs.hints = append(f.fs.hints, f.Name())

	return nil
}

func (fs *writebackLogFS) Open(name string) (storage.File, error) {
	f, err := fs.FS.Open(name)
	if err != nil {
		return nil, err
	}

	return writebackLogFile{File: f, fs: fs}, nil
}

func (fs *writebackLogFS) hinted() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	return slices.Clone(fs.hints)
}

// TestCoreHintsWritebackOnEveryStream checks the core runs the writeback
// workers over the storage it was given: each stream's segment is hinted once
// 256 KiB of records were written to it and not before, and Close ends the
// workers, or the test's bubble would find their goroutines still waiting.
func TestCoreHintsWritebackOnEveryStream(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		log := &writebackLogFS{}
		c, _ := newTestCore(t, func(o *coreOptions) {
			o.segmentCap = 1 << 20
			o.wrapFS = func(fs storage.FS) storage.FS { log.FS = fs; return log }
		})
		s := mustShare(t, c, 1)
		// One file for each stream, and the most whole records that stay
		// short of 256 KiB.
		const piece = 4 << 10

		short := int((256<<10 - 1) / format.RecordSize(format.KindWrite, piece))

		for i := range testStreams {
			f := testFile(byte(i + 1))
			for n := range short {
				mustWrite(t, c, s, f, int64(n*piece), make([]byte, piece))
			}

			synctest.Wait()

			if got := log.hinted(); len(got) != i {
				t.Fatalf(
					"hints with stream %d one record short of the step: got %v, want %d",
					i,
					got,
					i,
				)
			}

			mustWrite(t, c, s, f, int64(short*piece), make([]byte, piece))
			synctest.Wait()

			if got := log.hinted(); len(got) != i+1 {
				t.Fatalf("hints with stream %d at the step: got %v, want %d", i, got, i+1)
			}
		}

		if got := log.hinted(); got[0] == got[1] {
			t.Fatalf("both hints went to %s, want one for each stream's segment", got[0])
		}
	})
}
