package journal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform"
	"github.com/cubbit/dittofs/pkg/journal/internal/recovery"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// Restamp rewrites the installation ID in the format file of the journal in
// dir whose identity is expect, and changes nothing else. It is the one change
// to an existing journal's format file, made after a recovery import rebuilt
// the metadata store under a new installation ID. The file is replaced whole,
// never edited in place, so a crash leaves either the old file or the new one.
//
// Restamp fails as Open does when dir holds no journal or another one, and
// creates none. It reads no time and no setting: of its options it reads only
// the storage, the logger and the mount probe, and a clock when one is given
// times its one bounded read of the format file.
func Restamp(ctx context.Context, dir string, expect JournalID, install InstallationID, opts ...Option) error {
	cfg, err := resolveConfig(dir, opts)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	names, err := listJournal(cfg, dir)
	if err != nil {
		return err
	}
	ff, err := readFormatFile(ctx, cfg, expect)
	if err != nil {
		return err
	}
	if expect == (JournalID{}) || ff.Identity != expect {
		return &IdentityError{Found: ff.Identity, Installation: ff.Installation,
			Segments: recovery.TakenSegment(ctx, recovery.Deps{FS: cfg.Storage, Clock: clockOf(cfg), Log: cfg.Logger}, names)}
	}
	// The platform check guards the write, so it runs only once the identity
	// is known to be the caller's: a refused restamp has checked and written
	// nothing.
	if err := platform.CheckDir(dir, cfg.MountProbe); err != nil {
		return err
	}
	return replaceFormat(cfg.Storage, format.FormatFile{Version: ff.Version, Identity: expect, Installation: install})
}

// RebuildFormat writes a fresh format file for the journal in dir whose
// identity is expect, after an operator acknowledged the format file
// unreadable: from expect, install, the format version and gen, replacing the
// file whole. acked are the ranges the same acknowledgement names, each a
// segment header slot it covers whole.
//
// It writes only where at least one segment names expect — by a header that
// verifies naming it, or behind a header that names nothing or is acknowledged
// by a record that verifies under expect's seed — and no header names another
// identity. A header acknowledged over its whole slot counts as naming
// nothing, never as naming expect. A header naming another identity is a
// wrong mount or a lost journal: the rebuild fails naming the segment and
// writes nothing. A header slot no bounded read completed that acked does not
// cover fails with an UnreadableRangesError naming it, for it may name another
// identity. Where no segment names expect the journal is lost: the rebuild
// fails with ErrNoJournal. A format file that still verifies is never
// rebuilt: one naming expect is left as it stands, one naming another
// identity fails with an IdentityError. A format file naming a version this
// binary does not read is a newer binary's, never rebuilt: the call fails
// with ErrUnknownFormat and writes nothing.
//
// The version written is the highest format version a verifying header naming
// expect carries, or the active journal format version WithFormatVersion names
// (the first version when unset) when none names one: a header of a version
// this binary does not read decodes as naming nothing. A generation
// needs the replication extension's version, which this binary does not know,
// so a non-zero gen fails with ErrUnknownFormat and writes nothing.
//
// decision: a gen this binary cannot write is refused rather than dropped,
// because the generation is what fences a replicated journal, and a format
// file written without it would unfence the journal the store records under
// it. Overturned when the replication extension's format version lands, which
// then gives the version written and the field that carries gen.
func RebuildFormat(ctx context.Context, dir string, expect JournalID, install InstallationID, gen uint64, acked []SegmentRange, opts ...Option) error {
	cfg, err := resolveConfig(dir, opts)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if expect == (JournalID{}) {
		return fmt.Errorf("%w: a format file is rebuilt only for the identity the caller recorded", ErrIdentityMismatch)
	}
	if gen != 0 {
		return fmt.Errorf("%w: generation %d needs the replication extension's format version", ErrUnknownFormat, gen)
	}
	names, err := listJournal(cfg, dir)
	if err != nil {
		return err
	}
	ff, ferr := readFormatFile(ctx, cfg, expect)
	switch {
	case ferr == nil && ff.Identity == expect:
		return nil // the file verifies and names expect: nothing to rebuild
	case ferr == nil:
		return &IdentityError{Found: ff.Identity, Installation: ff.Installation,
			Segments: recovery.TakenSegment(ctx, recovery.Deps{FS: cfg.Storage, Clock: clockOf(cfg), Log: cfg.Logger}, names)}
	case isContextErr(ferr), errors.Is(ferr, ErrUnknownFormat):
		// A version this binary does not read is a newer binary's file,
		// whose fields this one cannot write back: overwriting it would
		// drop what that version carries.
		return ferr
	}
	ev, err := recovery.ReadFormatEvidence(ctx, recovery.Deps{
		FS:     cfg.Storage,
		Clock:  clockOf(cfg),
		Tracer: cfg.Tracer,
		Log:    cfg.Logger,
	}, expect, acked)
	if err != nil {
		return err
	}
	if ev.Foreign != 0 {
		return fmt.Errorf("%w: %w", ErrIdentityMismatch, ev.ForeignError())
	}
	if !ev.Names {
		return fmt.Errorf("%w: no segment of %s names journal %x", ErrNoJournal, dir, expect)
	}
	if err := platform.CheckDir(dir, cfg.MountProbe); err != nil {
		return err
	}
	version := ev.Version
	if version == 0 {
		version = cfg.FormatVersion
	}
	return replaceFormat(cfg.Storage, format.FormatFile{Version: version, Identity: expect, Installation: install})
}

// listJournal lists dir and answers the names it holds, refusing as
// Open does a directory missing or holding neither a format file nor a
// segment (ErrNoJournal) and one holding segments and no format file
// (ErrUnidentified).
func listJournal(cfg core.Config, dir string) ([]string, error) {
	names, err := cfg.Storage.List()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNoJournal, dir)
		}
		return nil, err
	}
	hasFormat, hasSegment := classifyListing(names)
	switch {
	case !hasFormat && !hasSegment:
		return nil, fmt.Errorf("%w: %s holds neither a format file nor a segment", ErrNoJournal, dir)
	case !hasFormat:
		return nil, fmt.Errorf("%w: %s holds a segment and no format file", ErrUnidentified, dir)
	}
	return names, nil
}

// readFormatFile reads and decodes the format file through the open's retry
// bound, answering a version this binary does not read with ErrUnknownFormat
// and a damaged file with ErrCorrupt, as Open does.
func readFormatFile(ctx context.Context, cfg core.Config, expect JournalID) (format.FormatFile, error) {
	ff, err := recovery.ReadFormat(ctx, recovery.Deps{
		FS:     cfg.Storage,
		Clock:  clockOf(cfg),
		Tracer: cfg.Tracer,
		Log:    cfg.Logger,
	}, expect)
	switch {
	case err == nil:
		return ff, nil
	case errors.Is(err, format.ErrUnknownVersion):
		return format.FormatFile{}, fmt.Errorf("%w: the format file names a version this binary does not read: %v", ErrUnknownFormat, err)
	case errors.Is(err, format.ErrDamaged):
		return format.FormatFile{}, fmt.Errorf("%w: the format file is damaged: %v", ErrCorrupt, err)
	}
	return format.FormatFile{}, err
}

// clockOf is the clock the calls that run no journal time their bounded reads
// by: the caller's where given, the system's otherwise.
func clockOf(cfg core.Config) core.Clock {
	if cfg.Clock != nil {
		return cfg.Clock
	}
	return systemClock{origin: time.Now()}
}

// isContextErr reports whether err is the caller's context ending.
func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// replaceFormat replaces the format file whole with ff: written and synced
// under the temporary name, renamed over the format file and the directory
// synced, so a crash leaves the old file or the new one, never a mix. A stale
// temporary an earlier replace left is removed first; on a failure before the
// rename the temporary is taken away, best effort, and the format file is
// never touched.
//
// decision: nothing excludes two replaces of one directory from running at
// once, because the calls that replace are an operator's, run one at a time
// over a shut journal, and no running journal reads the format file after its
// open. The ceiling is two concurrent replaces: one's removal of a stale
// temporary can take the other's, and the other's rename can then install a
// temporary the first has not finished writing. Overturned by a caller that
// replaces concurrently, which would need a lock over the directory.
func replaceFormat(st storage.FS, ff format.FormatFile) error {
	if err := st.Remove(format.FormatTmpName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := st.Create(format.FormatTmpName)
	if err != nil {
		return err
	}
	b := format.AppendFormatFile(nil, ff)
	if _, err := f.WriteAt(b, 0); err != nil {
		_ = f.Close()
		_ = st.Remove(format.FormatTmpName)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = st.Remove(format.FormatTmpName)
		return err
	}
	if err := f.Close(); err != nil {
		_ = st.Remove(format.FormatTmpName)
		return err
	}
	if err := st.Rename(format.FormatTmpName, format.FormatFileName); err != nil {
		return err
	}
	return st.SyncDir()
}
