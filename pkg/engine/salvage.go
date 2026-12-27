package engine

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/cubbit/dittofs/pkg/internal/dirsync"
	"github.com/cubbit/dittofs/pkg/journal"
)

// The salvage export's format (RFC 1 §3). A file holds a header, then one
// record per sealed piece, then one end record:
//
//	header: format (1) ‖ journal ID (16) ‖ tag (4) ‖ export ID (16) ‖ wrap length (4) ‖ wrap
//	record: kind 1 (1) ‖ file ID (16) ‖ offset (8) ‖ length (8) ‖ version length (4) ‖ version ‖ body length (4) ‖ body
//	end:    kind 2 (1) ‖ body length (4) ‖ body
//
// Every integer is big-endian. The header up to the export ID is the export
// the salvage key is bound to; each record's body is its bytes sealed by the
// export's Seal with associated data header ‖ file ID ‖ offset ‖ version ‖
// index, the record's place in the export from 0 (salvageIndexW), in the
// layout Seal documents. The end record's body is the count of records
// before it (salvageIndexW) sealed with associated data header ‖ kind 2, so a
// reader refuses a file with no end, a count that is not the records it read,
// a record copied over or moved past another, or bytes after the end: a copy
// cut between records is never read as whole. The kind bytes and a record's
// length are not sealed: a reader refuses any kind but these two and an end
// record that does not open, and checks each record's length against its
// opened body.
//
// decision: the format is the engine's own until RFC 26's recovery import
// defines the reader, which then owns it. Each record holds one version, as a
// held extent has one until RFC 12's holds retain older ones, which RFC 8
// §2.5's "older versions included" then needs.
const (
	salvageFormat   = 1
	salvageRecord   = 1 // a record's kind byte
	salvageEnd      = 2 // the end record's kind byte
	salvageKindW    = 1
	salvageFormatW  = 1  // the format byte
	salvageIDW      = 16 // a journal, export or file ID
	salvageTagW     = 4  // a tag
	salvageLenW     = 4  // a length word
	salvageOffW     = 8  // an offset or a length in bytes
	salvageVersionW = 16 // journal.Version.Bytes
	salvageIndexW   = 8  // a record's place in the export, or the end's count

	// salvageExportW is the export a salvage key is bound to: the header up to
	// its wrap.
	salvageExportW = salvageFormatW + salvageIDW + salvageTagW + salvageIDW
	// salvageRecordHeadW is a record's bytes before its body.
	salvageRecordHeadW = salvageKindW + salvageIDW + 2*salvageOffW + salvageLenW + salvageVersionW + salvageLenW

	// salvagePiece is the most of a held range one record covers, so an export
	// reads through one buffer of it whatever an extent's length.
	salvagePiece = 1 << 20
	// salvageSealRoom is the room past a piece left for a seal's overhead, so a
	// Seal working in place appends without growing the buffer.
	salvageSealRoom = 64

	salvageDirMode  fs.FileMode = 0o700
	salvageFileMode fs.FileMode = 0o600
)

// salvageFS is the filesystem calls an export or the sweep makes. osFS is the real one;
// a check passes a recorder around it, so the syncs and the rename are
// asserted to reach the filesystem.
type salvageFS interface {
	Mkdir(name string, perm fs.FileMode) error
	// Lstat describes name, not following a symbolic link.
	Lstat(name string) (fs.FileInfo, error)
	// ReadDir lists directory name.
	ReadDir(name string) ([]fs.DirEntry, error)
	// Create creates name, which must not exist, for writing.
	Create(name string) (salvageFile, error)
	Rename(oldName, newName string) error
	Remove(name string) error
	// SyncDir makes the entries of directory name durable.
	SyncDir(name string) error
}

// salvageFile is one export file being written.
type salvageFile interface {
	Write(p []byte) (int, error)
	Sync() error
	Close() error
}

type osFS struct{}

func (osFS) Mkdir(name string, perm fs.FileMode) error  { return os.Mkdir(name, perm) }
func (osFS) Lstat(name string) (fs.FileInfo, error)     { return os.Lstat(name) }
func (osFS) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(name) }
func (osFS) Rename(oldName, newName string) error       { return os.Rename(oldName, newName) }
func (osFS) Remove(name string) error                   { return os.Remove(name) }

func (osFS) Create(name string) (salvageFile, error) {
	return os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, salvageFileMode)
}

func (osFS) SyncDir(name string) error { return dirsync.Sync(name) }

// salvager writes salvage exports: sealed by seal, through fsys.
type salvager struct {
	seal Salvage
	fsys salvageFS
}

// export writes every held extent of tag on journal j, identified by id, to
// one sealed file under dir (RFC 1 §3): <dir>/<journal ID hex>/tag-<tag>-<export
// ID hex>.salvage, written as .tmp-<export ID hex> beside it and renamed once
// complete and synced, its directory, mode 0700, synced into dir before the
// file is made and synced again after the rename. It reads through a handle of the tag
// attached for the purpose with no limit at floor, the journal's floor, and
// closes it before it returns. A held range that reads missing or fails
// fails the export, naming the file and the range, and so does a handle the
// journal closed before the walk; a failed export removes its .tmp- file, or
// the renamed export when the sync after the rename fails.
//
// ponytail: exports every held extent of the tag, its one version each, with
// no record of which ranges a previous export already holds. Export only
// what changed since, keyed by version, if exports of large tags take long
// enough to show.
//
// decision: every export is sealed, never plaintext, since a stranded tag is
// one no share record names, so nothing here can establish that its share
// uses no transforms; an installation with no master key fails every export.
// Withdrawn when RFC 26 records a stranded tag's chain identity.
func (s salvager) export(ctx context.Context, j Journal, id journal.JournalID, floor journal.Version, tag journal.ShareTag, dir string) (err error) {
	h, err := j.Share(tag, 0, floor)
	if err != nil {
		return fmt.Errorf("engine: salvage tag %d: attach: %w", tag, err)
	}
	attached := true
	defer func() {
		if attached {
			if cerr := h.Close(); cerr != nil {
				err = errors.Join(err, fmt.Errorf("engine: salvage tag %d: close the handle: %w", tag, cerr))
			}
		}
	}()

	var exportID [salvageIDW]byte
	if _, err := rand.Read(exportID[:]); err != nil {
		return fmt.Errorf("engine: salvage tag %d: draw an export ID: %w", tag, err)
	}
	header := make([]byte, 0, salvageExportW)
	header = append(header, salvageFormat)
	header = append(header, id[:]...)
	header = binary.BigEndian.AppendUint32(header, uint32(tag))
	header = append(header, exportID[:]...)
	seal, err := s.seal.NewSeal(ctx, id, tag, header)
	if err != nil {
		return fmt.Errorf("engine: salvage tag %d: seal: %w", tag, err)
	}
	wrap := seal.Wrap()
	header = binary.BigEndian.AppendUint32(header, uint32(len(wrap))) //nolint:gosec // a wrapped key is tens of bytes
	header = append(header, wrap...)

	jdir := filepath.Join(dir, hex.EncodeToString(id[:]))
	if err := s.fsys.Mkdir(jdir, salvageDirMode); errors.Is(err, fs.ErrExist) {
		if err := checkSalvageDir(s.fsys, jdir); err != nil {
			return fmt.Errorf("engine: salvage tag %d: %w", tag, err)
		}
	} else if err != nil {
		return fmt.Errorf("engine: salvage tag %d: %w", tag, err)
	}
	// Synced on every export, not only the one that made jdir: one whose
	// sync failed left jdir behind, and a later export finding it must not
	// trust its entry is durable.
	if err := s.fsys.SyncDir(dir); err != nil {
		return fmt.Errorf("engine: salvage tag %d: %w", tag, err)
	}
	xid := hex.EncodeToString(exportID[:])
	tmp := filepath.Join(jdir, ".tmp-"+xid)
	f, err := s.fsys.Create(tmp)
	if err != nil {
		return fmt.Errorf("engine: salvage tag %d: %w", tag, err)
	}
	open, renamed := true, false
	defer func() {
		if err == nil || renamed {
			return
		}
		if open {
			_ = f.Close()
		}
		if rerr := s.fsys.Remove(tmp); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}()

	if _, err := f.Write(header); err != nil {
		return fmt.Errorf("engine: salvage tag %d: %w", tag, err)
	}
	if err := writeRecords(ctx, h, seal, header, f); err != nil {
		return fmt.Errorf("engine: salvage tag %d: %w", tag, err)
	}
	// Closed before the export is made durable, so a close that fails never
	// fails an export already complete on disk.
	attached = false
	if err := h.Close(); err != nil {
		return fmt.Errorf("engine: salvage tag %d: close the handle: %w", tag, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("engine: salvage tag %d: %w", tag, err)
	}
	open = false
	if err := f.Close(); err != nil {
		return fmt.Errorf("engine: salvage tag %d: %w", tag, err)
	}
	name := filepath.Join(jdir, "tag-"+strconv.FormatUint(uint64(tag), 10)+"-"+xid+".salvage")
	if err := s.fsys.Rename(tmp, name); err != nil {
		return fmt.Errorf("engine: salvage tag %d: %w", tag, err)
	}
	renamed = true
	if err := s.fsys.SyncDir(jdir); err != nil {
		// The export is removed, as a crash may undo its rename, and the next
		// export writes the tag again.
		return fmt.Errorf("engine: salvage tag %d: %w", tag, errors.Join(err, s.fsys.Remove(name)))
	}
	return nil
}

// checkSalvageDir refuses a journal's salvage directory that was found, not
// made, unless it is one the export would make: a directory, not a symbolic
// link, of mode salvageDirMode at most.
func checkSalvageDir(fsys salvageFS, jdir string) error {
	fi, err := fsys.Lstat(jdir)
	if err != nil {
		return err
	}
	// Windows reports every directory's mode as 0777, so only the type is
	// checked there.
	if !fi.IsDir() || runtime.GOOS != "windows" && fi.Mode().Perm()&^salvageDirMode != 0 {
		return fmt.Errorf("%s is %v, want a directory of mode %v at most", jdir, fi.Mode(), salvageDirMode)
	}
	return nil
}

// writeRecords writes one sealed record per held piece of every file h's tag
// holds, at most salvagePiece bytes and one held range each, reading through
// one buffer that each record is sealed in place in, then the end record
// sealing their count.
func writeRecords(ctx context.Context, h Handle, seal Seal, header []byte, f salvageFile) error {
	var count uint64
	buf := make([]byte, salvagePiece+salvageSealRoom)
	head := make([]byte, 0, salvageRecordHeadW)
	aad := make([]byte, 0, len(header)+salvageIDW+salvageOffW+salvageVersionW+salvageIndexW)
	for fid := range h.Files() {
		b := fid.Bytes()
		exts, err := h.Extents(fid)
		if err != nil {
			return fmt.Errorf("file %x: %w", b, err)
		}
		for _, e := range exts {
			for off, end := e.Off, e.Off+e.Len; off < end; {
				n := min(end-off, salvagePiece)
				p := buf[:n]
				_, missing, held, _, err := h.ReadAt(ctx, fid, off, p)
				switch {
				case err != nil:
					return fmt.Errorf("file %x range [%d, %d): %w", b, off, off+n, err)
				case len(missing) > 0:
					m := missing[0]
					return fmt.Errorf("file %x range [%d, %d) of a held extent reads missing", b, m.Off, m.Off+m.Len)
				case len(held) == 0 || held[0].Extent.Off != off || held[0].Extent.Len <= 0 || held[0].Extent.Len > n:
					return fmt.Errorf("file %x range [%d, %d) reads with no held range at its start within the read", b, off, off+n)
				}
				// One record per read: sealing in place overwrites the bytes
				// past the first held range, which the next read reads again.
				r := held[0]
				v := r.Version.Bytes()
				aad = append(aad[:0], header...)
				aad = append(aad, b[:]...)
				aad = binary.BigEndian.AppendUint64(aad, uint64(r.Extent.Off)) //nolint:gosec // a journal offset is never negative
				aad = append(aad, v[:]...)
				aad = binary.BigEndian.AppendUint64(aad, count)
				body := seal.Seal(p[:0], aad, p[:r.Extent.Len])

				head = append(head[:0], salvageRecord)
				head = append(head, b[:]...)
				head = binary.BigEndian.AppendUint64(head, uint64(r.Extent.Off)) //nolint:gosec // a journal offset is never negative
				head = binary.BigEndian.AppendUint64(head, uint64(r.Extent.Len)) //nolint:gosec // checked positive above
				head = binary.BigEndian.AppendUint32(head, salvageVersionW)
				head = append(head, v[:]...)
				head = binary.BigEndian.AppendUint32(head, uint32(len(body))) //nolint:gosec // at most salvagePiece+salvageSealRoom
				if _, err := f.Write(head); err != nil {
					return err
				}
				if _, err := f.Write(body); err != nil {
					return err
				}
				off += r.Extent.Len
				count++
			}
		}
	}
	// decision: Files yields nothing, with no error, on a handle the journal's
	// close has closed, so the walk counts only if the handle still answers
	// after it. A close before the listing leaves the walk empty, and this
	// probe is its only guard; a close after the listing fails the walk's own
	// Extents or ReadAt. Only ErrClosed fails it, as the zero file ID may
	// name another share's file. Withdrawn when Files reports the close.
	if _, err := h.Extents(journal.FileID{}); errors.Is(err, journal.ErrClosed) {
		return fmt.Errorf("the handle after the walk: %w", err)
	}
	aad = append(aad[:0], header...)
	aad = append(aad, salvageEnd)
	body := seal.Seal(buf[:0], aad, binary.BigEndian.AppendUint64(buf[:0], count))
	head = append(head[:0], salvageEnd)
	head = binary.BigEndian.AppendUint32(head, uint32(len(body))) //nolint:gosec // a sealed count, under salvageSealRoom+salvageIndexW
	if _, err := f.Write(head); err != nil {
		return err
	}
	_, err := f.Write(body)
	return err
}
