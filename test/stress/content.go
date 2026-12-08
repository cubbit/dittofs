package stress

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sync"
)

// large streams LargeFiles files front to back in writes of LargeWrite
// bytes, the last one short, syncing every seeded number of writes and at
// the end, as one writer copying large files does.
func large(ctx context.Context, e *env) error {
	d := e.drivers[0]
	const dir = "large"
	if err := d.Mkdir(ctx, dir); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	e.model.Mkdir(dir)
	for i := range e.scale.LargeFiles {
		half := e.scale.MaxLargeFile / 2
		size := int64(half + e.rng.IntN(e.scale.MaxLargeFile-half+1))
		if err := e.stream(ctx, d, path.Join(dir, fmt.Sprintf("f%d", i)), size); err != nil {
			return err
		}
	}

	return nil
}

// prefillSeed fixes the fill of each made buffer, so the same seed replays
// the same bytes.
const prefillSeed = 1

// prefill is one fill kind's bytes, made once before a run is timed, with the
// fill that made them.
type prefill struct {
	fill  Fill
	bytes []byte
}

// prefillCache holds the made buffers per write size, so a process makes
// each kind's bytes once however many runs write them.
var (
	prefillMu    sync.Mutex
	prefillCache = map[int][fillKinds]prefill{}
)

// makePrefill makes the large scenario's write bytes once, before the run is
// timed: one buffer per fill kind, of the run's largest write, each made with
// its kind at a fixed seed. The made buffers are the model's alone: a write
// copies a seeded kind's bytes into the run's own buffer and hands the system
// that, so every write of one kind holds the same bytes, the model records
// them from the made buffer, and nothing the system does to the buffer it
// was handed reaches the model.
func (e *env) makePrefill() {
	prefillMu.Lock()
	defer prefillMu.Unlock()
	made, ok := prefillCache[e.scale.LargeWrite]
	if !ok {
		for k := range made {
			f := Fill{Kind: FillKind(k), Seed: prefillSeed + uint64(k)}
			b := make([]byte, e.scale.LargeWrite)
			f.Bytes(b, 0)
			made[k] = prefill{fill: f, bytes: b}
		}
		prefillCache[e.scale.LargeWrite] = made
	}
	e.prefill = made
}

// writePrefill writes n bytes of a seeded fill kind to f, the file at p, at
// off, from a copy of its made buffer, and records the made bytes with their
// fill. The system gets the copy, so a write path that changes or keeps the
// buffer it was handed leaves the model's bytes as they were made.
func (e *env) writePrefill(ctx context.Context, f File, p string, off int64, n int) error {
	pf := &e.prefill[e.rng.IntN(len(e.prefill))]
	buf := e.buf[:n]
	copy(buf, pf.bytes)
	if err := f.WriteAt(ctx, buf, off); err != nil {
		return fmt.Errorf("write %s, %d bytes at offset %d: %w", p, n, off, err)
	}
	e.model.WriteData(p, off, pf.bytes[:n], pf.fill)

	return nil
}

func (e *env) stream(ctx context.Context, d Driver, p string, size int64) (err error) {
	f, err := e.create(ctx, d, p)
	if err != nil {
		return err
	}
	defer e.close(ctx, f, p, &err)

	syncIn := 1 + e.rng.IntN(e.scale.MaxSyncEvery)
	for off := int64(0); off < size; {
		n := int(min(int64(e.scale.LargeWrite), size-off))
		if err := e.writePrefill(ctx, f, p, off, n); err != nil {
			return err
		}
		off += int64(n)
		if syncIn--; syncIn == 0 {
			if err := f.Sync(ctx); err != nil {
				return fmt.Errorf("sync %s at offset %d: %w", p, off, err)
			}
			syncIn = 1 + e.rng.IntN(e.scale.MaxSyncEvery)
		}
	}
	if err := f.Sync(ctx); err != nil {
		return fmt.Errorf("sync %s: %w", p, err)
	}

	return nil
}

// smallFiles makes SmallFiles files in one directory, each created, written
// in one write of a seeded size, zero included, synced and closed.
func smallFiles(ctx context.Context, e *env) error {
	d := e.drivers[0]
	const dir = "small"
	if err := d.Mkdir(ctx, dir); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	e.model.Mkdir(dir)
	for i := range e.scale.SmallFiles {
		if err := e.smallFile(ctx, d, path.Join(dir, fmt.Sprintf("f%d", i))); err != nil {
			return err
		}
	}

	return nil
}

func (e *env) smallFile(ctx context.Context, d Driver, p string) (err error) {
	f, err := e.create(ctx, d, p)
	if err != nil {
		return err
	}
	defer e.close(ctx, f, p, &err)

	if n := e.rng.IntN(e.scale.MaxSmallFile + 1); n > 0 {
		if err := e.write(ctx, f, p, 0, n); err != nil {
			return err
		}
	}
	if err := f.Sync(ctx); err != nil {
		return fmt.Errorf("sync %s: %w", p, err)
	}

	return nil
}

// truncateOdds is one in how many of the overwrite scenario's steps is a
// truncate rather than a write.
const truncateOdds = 4

// overwrite extends a file to a seeded size without writing it, then
// overwrites seeded ranges inside it, truncating it down and up between
// them to sizes drawn up to OverwriteSize, so some ranges are never
// written, some are cut off, and some come back as zeros.
func overwrite(ctx context.Context, e *env) (err error) {
	d := e.drivers[0]
	const p = "overwrite"
	f, err := e.create(ctx, d, p)
	if err != nil {
		return err
	}
	defer e.close(ctx, f, p, &err)

	size := int64(0)
	truncate := func() error {
		size = e.rng.Int64N(int64(e.scale.OverwriteSize) + 1)
		if err := f.Truncate(ctx, size); err != nil {
			return fmt.Errorf("truncate %s to %d: %w", p, size, err)
		}
		e.model.Truncate(p, size)
		return nil
	}
	if err := truncate(); err != nil {
		return err
	}
	for range e.scale.Overwrites {
		if size == 0 || e.rng.IntN(truncateOdds) == 0 {
			if err := truncate(); err != nil {
				return err
			}
			continue
		}
		// Inside the file, though its tail may run past the end and extend it.
		off := e.rng.Int64N(size)
		n := 1 + e.rng.IntN(e.scale.MaxOverwrite)
		if err := e.write(ctx, f, p, off, n); err != nil {
			return err
		}
		size = max(size, off+int64(n))
	}
	if err := f.Sync(ctx); err != nil {
		return fmt.Errorf("sync %s: %w", p, err)
	}

	return nil
}

// create creates the file at p and records it.
func (e *env) create(ctx context.Context, d Driver, p string) (File, error) {
	f, err := d.Create(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", p, err)
	}
	e.model.Create(p)

	return f, nil
}

// write writes n bytes of a seeded fill to f, the file at p, at off, and
// records them.
func (e *env) write(ctx context.Context, f File, p string, off int64, n int) error {
	fill := Fill{Kind: FillKind(e.rng.IntN(int(fillKinds))), Seed: e.rng.Uint64()}
	buf := e.buf[:n]
	fill.Bytes(buf, 0)
	if err := f.WriteAt(ctx, buf, off); err != nil {
		return fmt.Errorf("write %s, %d bytes at offset %d: %w", p, n, off, err)
	}
	e.model.Write(p, off, int64(n), fill)

	return nil
}

// close closes f, the file at p, joining its error to *err.
func (e *env) close(ctx context.Context, f File, p string, err *error) {
	if cerr := f.Close(ctx); cerr != nil {
		*err = errors.Join(*err, fmt.Errorf("close %s: %w", p, cerr))
	}
}
