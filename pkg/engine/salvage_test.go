package engine_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keys/provider"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// The salvage export's layout as an operator's tool reads it, kept apart from
// the engine's constants so a writer that drifts from the format fails here.
const (
	exportFormat  = 1
	formatW       = 1
	idW           = 16 // a journal, export or file ID
	tagW          = 4
	exportBound   = formatW + idW + tagW + idW // format, journal ID, tag, export ID: what the salvage key is bound to
	offW          = 8
	kindW         = 1
	recordKind    = 1
	endKind       = 2
	recordHead    = kindW + idW + 2*offW // kind, file ID, offset, length
	countW        = 8                    // the end record's count of records
	word          = 4                    // a length word
	gcmNonce      = 12
	salvageKind   = "salvage-key" // RFC 5 Appendix B.2's kind of a salvage key's wrap
	storedWrapMin = 1 + 2 + word  // provider kind, master-key ID length, wrap length
)

var (
	salvageJournal = journal.JournalID{0x5a}
	strandedTag    = journal.ShareTag(7)
	servedTag      = journal.ShareTag(8)
)

// salvageKey is a real provider over a fresh key file, as the content wiring
// builds one, and the master key the file holds, which an operator's tool
// unwraps a salvage key with.
func salvageKey(t testing.TB) (engine.Salvage, []byte) {
	t.Helper()
	const pass = "the salvage test's passphrase"
	raw, err := keyprovider.GenerateWeakKeyFile(pass)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, master, err := keyfile.Open(raw, pass)
	if err != nil {
		t.Fatal(err)
	}
	p := newProvider(t, provider.Config{KeyFile: path, Passphrase: pass})
	return content.NewSalvage(func(context.Context, journal.JournalID, journal.ShareTag) (keys.SalvageWrapper, func(), error) {
		return p, func() {}, nil
	}), master
}

func newProvider(t testing.TB, cfg provider.Config) *provider.Provider {
	t.Helper()
	p, err := provider.New(t.Context(), cfg, provider.Deps{
		Records: keystest.NewRecords(), Rand: rand.Reader, Store: [16]byte{1},
		KeysObjects: func(context.Context, entity.NamespaceID) (provider.ControlStore, error) {
			return nil, errors.New("a salvage test writes no keys object")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// salvageRecord is one record an export holds, unsealed.
type salvageRecord struct {
	file    [16]byte
	off, n  int64
	version [16]byte
	plain   []byte
}

// salvageExport is an export file as an operator's tool reads it: its header,
// its salvage key unwrapped with master, and its records unsealed.
type salvageExport struct {
	journal [16]byte
	tag     uint32
	key     []byte
	records []salvageRecord
	// starts is where each record begins in the file, the end record last.
	starts []int
}

// readExport reads b, an export file, unwrapping its salvage key with master
// under RFC 5's salvage-key associated data and opening each record under
// header ‖ file ID ‖ offset ‖ version ‖ index, as nothing of the seal is kept. It
// refuses a file whose end record is missing, does not open under header ‖
// kind, counts other than the records before it, or has bytes after it.
func readExport(b, master []byte) (salvageExport, error) {
	var x salvageExport
	if len(b) < exportBound+word || b[0] != exportFormat {
		return x, errors.New("no header of format 1")
	}
	copy(x.journal[:], b[1:17])
	x.tag = binary.BigEndian.Uint32(b[17:21])
	bound := b[:exportBound]
	n := int(binary.BigEndian.Uint32(b[exportBound:]))
	at := exportBound + word
	if len(b) < at+n {
		return x, errors.New("the wrap runs past the file")
	}
	stored := b[at : at+n]
	header := b[:at+n]
	at += n

	if len(stored) < storedWrapMin {
		return x, errors.New("a stored wrap too short")
	}
	idLen := int(binary.BigEndian.Uint16(stored[1:3]))
	if len(stored) < storedWrapMin+idLen {
		return x, errors.New("a stored wrap whose ID runs past it")
	}
	wrap := stored[storedWrapMin+idLen:]
	aad := binary.BigEndian.AppendUint32(nil, 0) // no namespace
	aad = binary.BigEndian.AppendUint32(aad, uint32(len(salvageKind)))
	aad = append(aad, salvageKind...)
	aad = binary.BigEndian.AppendUint32(aad, uint32(len(bound)))
	aad = append(aad, bound...)
	mk, err := gcmOf(master)
	if err != nil {
		return x, err
	}
	if len(wrap) < gcmNonce {
		return x, errors.New("a wrap shorter than its nonce")
	}
	if x.key, err = mk.Open(nil, wrap[:gcmNonce], wrap[gcmNonce:], aad); err != nil {
		return x, fmt.Errorf("unwrap the salvage key: %w", err)
	}
	k, err := gcmOf(x.key)
	if err != nil {
		return x, err
	}

	for {
		if at == len(b) {
			return x, errors.New("no end record: the export is cut short")
		}
		x.starts = append(x.starts, at)
		if b[at] == endKind {
			if len(b) < at+kindW+word {
				return x, errors.New("an end record head runs past the file")
			}
			bn := int(binary.BigEndian.Uint32(b[at+kindW:]))
			at += kindW + word
			if len(b) != at+bn || bn < gcmNonce {
				return x, errors.New("the end record is not the file's last bytes")
			}
			body := b[at:]
			count, err := k.Open(nil, body[len(body)-gcmNonce:], body[:len(body)-gcmNonce], append(slices.Clone(header), endKind))
			if err != nil {
				return x, fmt.Errorf("open the end record: %w", err)
			}
			if len(count) != countW || binary.BigEndian.Uint64(count) != uint64(len(x.records)) {
				return x, fmt.Errorf("the end record counts %x, the export holds %d records", count, len(x.records))
			}
			return x, nil
		}
		var r salvageRecord
		if len(b) < at+recordHead+word || b[at] != recordKind {
			return x, errors.New("a record head runs past the file or has no record kind")
		}
		at += kindW
		copy(r.file[:], b[at:])
		r.off = int64(binary.BigEndian.Uint64(b[at+idW:]))
		r.n = int64(binary.BigEndian.Uint64(b[at+idW+offW:]))
		at += recordHead - kindW
		vn := int(binary.BigEndian.Uint32(b[at:]))
		at += word
		if vn != len(r.version) || len(b) < at+vn+word {
			return x, fmt.Errorf("a version of %d bytes", vn)
		}
		copy(r.version[:], b[at:])
		at += vn
		bn := int(binary.BigEndian.Uint32(b[at:]))
		at += word
		if len(b) < at+bn || bn < gcmNonce {
			return x, errors.New("a body runs past the file")
		}
		body := b[at : at+bn]
		at += bn
		raad := slices.Concat(header, r.file[:], binary.BigEndian.AppendUint64(nil, uint64(r.off)), r.version[:], binary.BigEndian.AppendUint64(nil, uint64(len(x.records))))
		nonce := body[len(body)-gcmNonce:]
		if r.plain, err = k.Open(nil, nonce, body[:len(body)-gcmNonce], raad); err != nil {
			return x, fmt.Errorf("open the record of %x at %d: %w", r.file, r.off, err)
		}
		if int64(len(r.plain)) != r.n {
			return x, fmt.Errorf("the record of %x at %d holds %d bytes, its head says %d", r.file, r.off, len(r.plain), r.n)
		}
		x.records = append(x.records, r)
	}
}

func gcmOf(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// stranded is a fake journal holding three files under the stranded tag, one
// of a 3 MiB extent, one whose first MiB holds two versions, and one past a
// hole, and one file under a served tag. It returns the records an export of
// the stranded tag holds, by file and offset, and the served file's bytes.
func stranded(t *testing.T) (*enginetest.FakeJournal, []salvageRecord, []byte) {
	t.Helper()
	j := enginetest.NewFakeJournal()
	if err := j.SetVersionLimit(journal.Version{Counter: 1 << 40}); err != nil {
		t.Fatal(err)
	}
	h, err := j.Share(strandedTag, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	var want []salvageRecord
	write := func(h engine.Handle, id byte, off int64, n int) ([]byte, journal.Version) {
		b := make([]byte, n)
		rand.Read(b)
		v, err := h.WriteAt(t.Context(), journal.NewFileID([16]byte{id}), off, b, 1)
		if err != nil {
			t.Fatal(err)
		}
		return b, v
	}
	rec := func(id byte, off int64, b []byte, v journal.Version) salvageRecord {
		return salvageRecord{file: [16]byte{id}, off: off, n: int64(len(b)), version: v.Bytes(), plain: b}
	}

	const mib = 1 << 20
	big, vb := write(h, 'a', 0, 3*mib)
	for i := range int64(3) {
		want = append(want, rec('a', i*mib, big[i*mib:(i+1)*mib], vb))
	}
	two, v1 := write(h, 'b', 0, 100<<10)
	mid, v2 := write(h, 'b', 40<<10, 10<<10)
	want = append(want, rec('b', 0, two[:40<<10], v1), rec('b', 40<<10, mid, v2), rec('b', 50<<10, two[50<<10:], v1))
	far, vf := write(h, 'c', 1<<30, 5)
	want = append(want, rec('c', 1<<30, far, vf))
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	hs, err := j.Share(servedTag, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	served, _ := write(hs, 'd', 0, 4<<10)
	if err := hs.Close(); err != nil {
		t.Fatal(err)
	}
	return j, want, served
}

func byPlace(a, b salvageRecord) int {
	if c := bytes.Compare(a.file[:], b.file[:]); c != 0 {
		return c
	}
	return int(a.off - b.off)
}

// exportsIn is the export files and the .tmp- files in dir's journal
// directory.
func exportsIn(t *testing.T, dir string) (exports, tmps []string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, hex.EncodeToString(salvageJournal[:])))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			tmps = append(tmps, e.Name())
		} else {
			exports = append(exports, e.Name())
		}
	}
	return exports, tmps
}

// An export holds every held extent of the stranded tag, byte for byte after
// unsealing, each record with its file, offset and version, cut at 1 MiB and
// at each held range, and nothing of the served tag; no plaintext of the tag
// shows in the file; its directory is 0700 and the file 0600; and the file is synced, closed,
// renamed and its directory synced, the new directory synced into its parent
// first. A dropped or truncated extent, a split losing bytes, a version from
// the wrong range, an unsealed record, or a sync missing or before the last
// write fails here.
func TestSalvageExportHoldsEveryHeldExtentSealed(t *testing.T) {
	j, want, served := stranded(t)
	s, master := salvageKey(t)
	dir := t.TempDir()
	rec := &engine.FSRecord{}
	if err := engine.ExportTag(t.Context(), s, rec, j, salvageJournal, journal.Version{}, strandedTag, dir); err != nil {
		t.Fatalf("export the stranded tag: %v", err)
	}

	exports, tmps := exportsIn(t, dir)
	if len(exports) != 1 || len(tmps) != 0 {
		t.Fatalf("after one export the journal directory holds %v and %v, want one export and no .tmp- file", exports, tmps)
	}
	name := exports[0]
	if !strings.HasPrefix(name, fmt.Sprintf("tag-%d-", strandedTag)) || !strings.HasSuffix(name, ".salvage") {
		t.Errorf("export named %q, want tag-%d-<export ID>.salvage", name, strandedTag)
	}
	jdir := filepath.Join(dir, hex.EncodeToString(salvageJournal[:]))
	for _, c := range []struct {
		path string
		want os.FileMode
	}{{jdir, 0o700}, {filepath.Join(jdir, name), 0o600}} {
		fi, err := os.Stat(c.path)
		if err != nil {
			t.Fatal(err)
		}
		// Windows reports no Unix mode.
		if runtime.GOOS != "windows" && fi.Mode().Perm() != c.want {
			t.Errorf("%s has mode %v, want %v", c.path, fi.Mode().Perm(), c.want)
		}
	}

	b, err := os.ReadFile(filepath.Join(jdir, name))
	if err != nil {
		t.Fatal(err)
	}
	x, err := readExport(b, master)
	if err != nil {
		t.Fatalf("read the export: %v", err)
	}
	if x.journal != salvageJournal || x.tag != uint32(strandedTag) {
		t.Errorf("export header names journal %x tag %d, want %x tag %d", x.journal, x.tag, salvageJournal, strandedTag)
	}
	got := slices.SortedFunc(slices.Values(x.records), byPlace)
	if len(got) != len(want) {
		t.Fatalf("export holds %d records, want %d", len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.file != w.file || g.off != w.off || g.n != w.n || g.version != w.version || !bytes.Equal(g.plain, w.plain) {
			t.Errorf("record %d: file %x at %d, %d bytes, version %x; want file %x at %d, %d bytes, version %x, bytes equal %v",
				i, g.file[:1], g.off, g.n, g.version, w.file[:1], w.off, w.n, w.version, bytes.Equal(g.plain, w.plain))
		}
	}
	for _, w := range append(want, salvageRecord{plain: served}) {
		if p := w.plain[:min(len(w.plain), 32)]; bytes.Contains(b, p) {
			t.Errorf("the export holds the plaintext of %x at %d", w.file[:1], w.off)
		}
	}

	tmp := filepath.Join(jdir, ".tmp-"+strings.TrimSuffix(name[len(fmt.Sprintf("tag-%d-", strandedTag)):], ".salvage"))
	wantCalls := [][]string{
		{"mkdir", jdir}, {"syncdir", dir}, {"create", tmp}, {"write", tmp}, {"sync", tmp}, {"close", tmp},
		{"rename", tmp, filepath.Join(jdir, name)}, {"syncdir", jdir},
	}
	if calls := rec.Calls(); !slices.EqualFunc(calls, wantCalls, slices.Equal) {
		t.Errorf("filesystem calls %q, want %q", calls, wantCalls)
	}
}

// Two exports of one tag are sealed under different salvage keys, and the
// second, finding the journal's directory, makes none and still syncs it into
// its parent, as the first's sync may have failed. A garbage wrap fails the reader, and so does a body moved to
// another offset: a wrap nobody checks, or associated data that omits the
// offset, fails here.
func TestSalvageExportsTakeFreshKeysBoundToTheirRecords(t *testing.T) {
	j, _, _ := stranded(t)
	s, master := salvageKey(t)
	dir := t.TempDir()
	if err := engine.ExportTag(t.Context(), s, nil, j, salvageJournal, journal.Version{}, strandedTag, dir); err != nil {
		t.Fatal(err)
	}
	rec := &engine.FSRecord{}
	if err := engine.ExportTag(t.Context(), s, rec, j, salvageJournal, journal.Version{}, strandedTag, dir); err != nil {
		t.Fatal(err)
	}
	calls := rec.Calls()
	if slices.ContainsFunc(calls, func(c []string) bool { return c[0] == "mkdir" }) || !slices.ContainsFunc(calls, func(c []string) bool { return c[0] == "syncdir" && c[1] == dir }) {
		t.Errorf("the second export's calls %q: want no directory made and the journal's directory synced into its parent again", calls)
	}
	exports, _ := exportsIn(t, dir)
	if len(exports) != 2 {
		t.Fatalf("after two exports the directory holds %v, want two", exports)
	}
	var files, salvageKeys [][]byte
	for _, name := range exports {
		b, err := os.ReadFile(filepath.Join(dir, hex.EncodeToString(salvageJournal[:]), name))
		if err != nil {
			t.Fatal(err)
		}
		x, err := readExport(b, master)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		files, salvageKeys = append(files, b), append(salvageKeys, x.key)
	}
	if bytes.Equal(salvageKeys[0], salvageKeys[1]) {
		t.Error("two exports of one tag are sealed under one salvage key")
	}

	b := files[0]
	wrapAt := exportBound + word
	garbled := bytes.Clone(b)
	garbled[wrapAt+int(binary.BigEndian.Uint32(b[exportBound:]))-1] ^= 1 // the wrap's tag
	if _, err := readExport(garbled, master); err == nil || !strings.Contains(err.Error(), "unwrap") {
		t.Errorf("an export with a garbage wrap reads with %v, want the unwrap refused", err)
	}
	moved := bytes.Clone(b)
	first := wrapAt + int(binary.BigEndian.Uint32(b[exportBound:]))
	off := moved[first+kindW+idW : first+kindW+idW+offW]
	binary.BigEndian.PutUint64(off, binary.BigEndian.Uint64(off)+1<<20)
	if _, err := readExport(moved, master); err == nil || !strings.Contains(err.Error(), "open the record") {
		t.Errorf("an export whose first body moved to another offset reads with %v, want its record refused", err)
	}
}

// An export ends in a sealed count of its records, and each record is sealed
// to its place, so a copy cut between records, missing a record, with one
// copied over or moved past another, or with bytes past its end fails the
// reader. A writer with no end record, counting other than the records it
// wrote, or sealing no record's place fails the export's first read here.
func TestSalvageExportEndsInASealedCountOfItsRecords(t *testing.T) {
	j, _, _ := stranded(t)
	s, master := salvageKey(t)
	dir := t.TempDir()
	if err := engine.ExportTag(t.Context(), s, nil, j, salvageJournal, journal.Version{}, strandedTag, dir); err != nil {
		t.Fatal(err)
	}
	exports, _ := exportsIn(t, dir)
	if len(exports) != 1 {
		t.Fatalf("after one export the directory holds %v, want one", exports)
	}
	b, err := os.ReadFile(filepath.Join(dir, hex.EncodeToString(salvageJournal[:]), exports[0]))
	if err != nil {
		t.Fatal(err)
	}
	x, err := readExport(b, master)
	if err != nil {
		t.Fatalf("read the export: %v", err)
	}
	if len(x.records) < 3 || len(x.starts) != len(x.records)+1 {
		t.Fatalf("the export holds %d records starting at %v, want at least three and one end", len(x.records), x.starts)
	}
	end := x.starts[len(x.starts)-1]
	last := x.starts[len(x.starts)-2]
	for _, c := range []struct {
		name string
		b    []byte
		want string
	}{
		{"cut before its end record", b[:end], "no end record"},
		{"cut between two records", b[:last], "no end record"},
		{"its last record dropped", slices.Concat(b[:last], b[end:]), "the end record counts"},
		{"a byte after its end", append(bytes.Clone(b), 0), "not the file's last bytes"},
		{"its end record's count flipped", slices.Concat(b[:end+kindW+word], []byte{b[end+kindW+word] ^ 1}, b[end+kindW+word+1:]), "open the end record"},
		{"its first record copied over its second", slices.Concat(b[:x.starts[1]], b[x.starts[0]:x.starts[1]], b[x.starts[2]:]), "open the record"},
		{"its first two records swapped", slices.Concat(b[:x.starts[0]], b[x.starts[1]:x.starts[2]], b[x.starts[0]:x.starts[1]], b[x.starts[2]:]), "open the record"},
	} {
		if _, err := readExport(c.b, master); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("an export %s reads with %v, want %q", c.name, err, c.want)
		}
	}
}

// With no master key the content wiring refuses the seal, here as the zero
// Salvage does (the content tests reach the same refusal through Keys), and
// the export writes nothing at all, not even its directory: a plaintext
// fallback or a partial export fails here.
func TestSalvageExportWithoutAMasterKeyWritesNothing(t *testing.T) {
	j, _, _ := stranded(t)
	dir := t.TempDir()
	err := engine.ExportTag(t.Context(), content.Salvage{}, nil, j, salvageJournal, journal.Version{}, strandedTag, dir)
	if !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Errorf("export with no master key: %v, want the wiring's refusal", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("salvage path after a refused seal holds %v, %v; want nothing", entries, err)
	}
}

// A held range that fails to read on the journal's storage fails the export,
// naming the file and the range, and leaves no file; with the fault lifted
// the next export holds the range. A gap exported as complete fails here.
func TestSalvageExportFailsOnAHeldRangeThatDoesNotRead(t *testing.T) {
	f := journaltest.New(t)
	id := journal.NewFileID([16]byte{'r'})
	p := make([]byte, 8<<10)
	rand.Read(p)
	if _, err := f.Share(1).WriteAt(t.Context(), id, 4096, p, 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Detach(1); err != nil {
		t.Fatal(err)
	}
	s, master := salvageKey(t)
	dir := t.TempDir()
	j := engine.JournalOf(f.J)

	if err := f.Seam.Schedule(kit.Failing(kit.OpRead, "*.seg", 0, syscall.EIO)); err != nil {
		t.Fatal(err)
	}
	err := engine.ExportTag(t.Context(), s, nil, j, salvageJournal, f.Floor(), journaltest.Tag(1), dir)
	b := id.Bytes()
	if !errors.Is(err, syscall.EIO) || !strings.Contains(err.Error(), hex.EncodeToString(b[:])) || !strings.Contains(err.Error(), "[4096, 12288)") {
		t.Errorf("export over a failing read: %v, want the read's EIO naming file %x and range [4096, 12288)", err, b)
	}
	if exports, tmps := exportsIn(t, dir); len(exports)+len(tmps) != 0 {
		t.Errorf("a failed export left %v and %v, want nothing", exports, tmps)
	}

	f.Seam.SetFault(nil)
	if err := engine.ExportTag(t.Context(), s, nil, j, salvageJournal, f.Floor(), journaltest.Tag(1), dir); err != nil {
		t.Fatalf("export with the fault lifted: %v", err)
	}
	exports, _ := exportsIn(t, dir)
	if len(exports) != 1 {
		t.Fatalf("after the retried export the directory holds %v, want one export", exports)
	}
	raw, err := os.ReadFile(filepath.Join(dir, hex.EncodeToString(salvageJournal[:]), exports[0]))
	if err != nil {
		t.Fatal(err)
	}
	x, err := readExport(raw, master)
	if err != nil || len(x.records) != 1 || x.records[0].off != 4096 || !bytes.Equal(x.records[0].plain, p) {
		t.Errorf("the retried export: %d records, %v; want the range at 4096 whole", len(x.records), err)
	}
}

// missingJournal is a journal whose handle reports every read of one file
// missing: a fault around the real fake journal.
type missingJournal struct {
	engine.Journal
	file journal.FileID
}

func (j missingJournal) Share(tag journal.ShareTag, limit int64, floor journal.Version) (engine.Handle, error) {
	h, err := j.Journal.Share(tag, limit, floor)
	return missingHandle{h, j.file}, err
}

type missingHandle struct {
	engine.Handle
	file journal.FileID
}

func (h missingHandle) ReadAt(ctx context.Context, id journal.FileID, off int64, p []byte) (int, []journal.Extent, []journal.Held, journal.Version, error) {
	if id == h.file {
		return 0, []journal.Extent{{Off: off, Len: int64(len(p))}}, nil, journal.Version{}, nil
	}
	return h.Handle.ReadAt(ctx, id, off, p)
}

// misheldJournal is a fault around the fake journal: its handle's reads of file
// report the first held range one byte wider than the read, or, with shift,
// starting one byte into it with its own length.
type misheldJournal struct {
	engine.Journal
	file  journal.FileID
	shift bool // the range starts one byte into the read instead
}

func (j misheldJournal) Share(tag journal.ShareTag, limit int64, floor journal.Version) (engine.Handle, error) {
	h, err := j.Journal.Share(tag, limit, floor)
	return misheldHandle{h, j.file, j.shift}, err
}

type misheldHandle struct {
	engine.Handle
	file  journal.FileID
	shift bool
}

func (h misheldHandle) ReadAt(ctx context.Context, id journal.FileID, off int64, p []byte) (int, []journal.Extent, []journal.Held, journal.Version, error) {
	n, missing, held, asOf, err := h.Handle.ReadAt(ctx, id, off, p)
	if id == h.file && len(held) > 0 {
		if h.shift {
			held[0].Extent.Off++
		} else {
			held[0].Extent.Len++
		}
	}
	return n, missing, held, asOf, err
}

// A held range reported past the read's end, or starting after its start,
// fails the export and leaves nothing: a writer sealing the buffer's stale
// bytes past the read, or recording a range at the read's offset that starts
// later, fails here.
func TestSalvageExportFailsOnAHeldRangeNotAtTheRead(t *testing.T) {
	for _, c := range []struct {
		name  string
		shift bool
	}{{"wider than the read", false}, {"starting into the read", true}} {
		t.Run(c.name, func(t *testing.T) {
			fj, _, _ := stranded(t)
			s, _ := salvageKey(t)
			dir := t.TempDir()
			j := misheldJournal{fj, journal.NewFileID([16]byte{'c'}), c.shift}
			err := engine.ExportTag(t.Context(), s, nil, j, salvageJournal, journal.Version{}, strandedTag, dir)
			if err == nil || !strings.Contains(err.Error(), "reads with no held range at its start") {
				t.Errorf("export over a held range %s: %v, want it refused", c.name, err)
			}
			if exports, tmps := exportsIn(t, dir); len(exports)+len(tmps) != 0 {
				t.Errorf("a failed export left %v and %v, want nothing", exports, tmps)
			}
		})
	}
}

// A listed extent that reads missing fails the export naming the file and the
// range, and leaves no .tmp- file: an export with a gap fails here.
func TestSalvageExportFailsOnAHeldRangeReadMissing(t *testing.T) {
	fj, _, _ := stranded(t)
	s, _ := salvageKey(t)
	dir := t.TempDir()
	j := missingJournal{fj, journal.NewFileID([16]byte{'c'})}
	err := engine.ExportTag(t.Context(), s, nil, j, salvageJournal, journal.Version{}, strandedTag, dir)
	want := hex.EncodeToString([]byte{'c'}) + strings.Repeat("00", 15)
	if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), fmt.Sprintf("[%d, %d) of a held extent reads missing", 1<<30, 1<<30+5)) {
		t.Errorf("export over a missing range: %v, want it failed naming file %s and range [%d, %d) as missing", err, want, 1<<30, 1<<30+5)
	}
	if exports, tmps := exportsIn(t, dir); len(exports)+len(tmps) != 0 {
		t.Errorf("a failed export left %v and %v, want nothing", exports, tmps)
	}
}

// One export of a 64 MiB extent allocates under 2 MiB: an extent read whole
// fails here. TotalAlloc counts the whole process, so this test and its
// package's others stay serial.
func TestSalvageExportReadsThroughOneBuffer(t *testing.T) {
	j := enginetest.NewFakeJournal()
	if err := j.SetVersionLimit(journal.Version{Counter: 1 << 40}); err != nil {
		t.Fatal(err)
	}
	h, err := j.Share(strandedTag, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(t.Context(), journal.NewFileID([16]byte{'x'}), 0, make([]byte, 64<<20), 1); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	s, _ := salvageKey(t)
	dir := t.TempDir()

	const budget = 2 << 20
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := engine.ExportTag(t.Context(), s, nil, j, salvageJournal, journal.Version{}, strandedTag, dir); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got >= budget {
		t.Errorf("an export of a 64 MiB extent allocated %d bytes, want under %d", got, budget)
	}
}

// An export of any set of writes on the stranded tag, read back by the
// independent reader above, holds exactly the bytes and versions the
// journal's own reads serve, each held byte once: a writer whose records
// overlap, skip a byte, or frame a field apart from the reader's layout fails
// here. Each five input bytes are one write: its file, offset and length.
func FuzzSalvageExportReadsBack(f *testing.F) {
	f.Add([]byte{0, 0, 10, 0, 20, 0, 5, 3, 0, 1, 1, 0, 0, 0, 255})
	f.Add([]byte{2, 255, 255, 255, 255, 2, 0, 0, 0, 1})
	s, master := salvageKey(f)
	f.Fuzz(func(t *testing.T, in []byte) {
		const writeW, maxWrites, files, offUnit, lenUnit = 5, 32, 3, 64, 32
		j := enginetest.NewFakeJournal()
		if err := j.SetVersionLimit(journal.Version{Counter: 1 << 40}); err != nil {
			t.Fatal(err)
		}
		h, err := j.Share(strandedTag, 0, journal.Version{})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i+writeW <= len(in) && i < maxWrites*writeW; i += writeW {
			id := journal.NewFileID([16]byte{in[i] % files})
			off := int64(binary.BigEndian.Uint16(in[i+1:])) * offUnit
			n := int(binary.BigEndian.Uint16(in[i+3:]))*lenUnit + 1 // up to 2 MiB, past a record's cut
			b := bytes.Repeat([]byte{byte(i/writeW) + 1}, n)        // a crasher replays the same bytes
			if _, err := h.WriteAt(t.Context(), id, off, b, 1); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := engine.ExportTag(t.Context(), s, nil, j, salvageJournal, journal.Version{}, strandedTag, dir); err != nil {
			t.Fatal(err)
		}
		exports, _ := exportsIn(t, dir)
		if len(exports) != 1 {
			t.Fatalf("an export left %v, want one file", exports)
		}
		b, err := os.ReadFile(filepath.Join(dir, hex.EncodeToString(salvageJournal[:]), exports[0]))
		if err != nil {
			t.Fatal(err)
		}
		x, err := readExport(b, master)
		if err != nil {
			t.Fatalf("read the export back: %v", err)
		}
		h, err = j.Share(strandedTag, 0, journal.Version{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := h.Close(); err != nil {
				t.Error(err)
			}
		}()
		seen := map[[16]byte]int64{}
		for _, r := range slices.SortedFunc(slices.Values(x.records), byPlace) {
			id := journal.NewFileID(r.file)
			p := make([]byte, r.n)
			_, missing, held, _, err := h.ReadAt(t.Context(), id, r.off, p)
			if err != nil || len(missing) != 0 || len(held) != 1 || held[0].Version.Bytes() != r.version || !bytes.Equal(p, r.plain) {
				t.Fatalf("record of %x at [%d, %d): the journal reads it as %v, missing %v, held %v; want one held range of version %x with the record's bytes",
					r.file[:1], r.off, r.off+r.n, err, missing, held, r.version)
			}
			if r.off < seen[r.file] {
				t.Fatalf("record of %x at %d overlaps the one before, which ends at %d", r.file[:1], r.off, seen[r.file])
			}
			seen[r.file] = r.off + r.n
		}
		var held, exported int64
		for id := range h.Files() {
			exts, err := h.Extents(id)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range exts {
				held += e.Len
			}
		}
		for _, r := range x.records {
			exported += r.n
		}
		if exported != held {
			t.Fatalf("the export holds %d bytes, the tag holds %d", exported, held)
		}
	})
}

// mergedJournal is a fault around the fake journal: its handles list a
// file's touching extents as one, an Extents answer stale against ReadAt as a
// write landing between the two would give, so one read spans held ranges of
// different versions. The journal itself lists them apart.
type mergedJournal struct{ engine.Journal }

func (j mergedJournal) Share(tag journal.ShareTag, limit int64, floor journal.Version) (engine.Handle, error) {
	h, err := j.Journal.Share(tag, limit, floor)
	return mergedHandle{h}, err
}

type mergedHandle struct{ engine.Handle }

func (h mergedHandle) Extents(id journal.FileID) ([]journal.Extent, error) {
	exts, err := h.Handle.Extents(id)
	var out []journal.Extent
	for _, e := range exts {
		if n := len(out); n > 0 && out[n-1].Off+out[n-1].Len == e.Off {
			out[n-1].Len += e.Len
			continue
		}
		out = append(out, e)
	}
	return out, err
}

// A read spanning held ranges of two versions is cut at each, every record
// one version: a writer that seals a whole read under its first range's
// version, or skips past the read's end, fails here.
func TestSalvageExportCutsAReadAtEachHeldRange(t *testing.T) {
	fj, want, _ := stranded(t)
	s, master := salvageKey(t)
	dir := t.TempDir()
	if err := engine.ExportTag(t.Context(), s, nil, mergedJournal{fj}, salvageJournal, journal.Version{}, strandedTag, dir); err != nil {
		t.Fatal(err)
	}
	exports, _ := exportsIn(t, dir)
	if len(exports) != 1 {
		t.Fatalf("the directory holds %v, want one export", exports)
	}
	b, err := os.ReadFile(filepath.Join(dir, hex.EncodeToString(salvageJournal[:]), exports[0]))
	if err != nil {
		t.Fatal(err)
	}
	x, err := readExport(b, master)
	if err != nil {
		t.Fatal(err)
	}
	got := slices.SortedFunc(slices.Values(x.records), byPlace)
	if len(got) != len(want) {
		t.Fatalf("export holds %d records, want %d", len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.file != w.file || g.off != w.off || g.n != w.n || g.version != w.version || !bytes.Equal(g.plain, w.plain) {
			t.Errorf("record %d: file %x at %d, %d bytes, version %x; want file %x at %d, %d bytes, version %x", i, g.file[:1], g.off, g.n, g.version, w.file[:1], w.off, w.n, w.version)
		}
	}
}

// Each filesystem step of an export that fails, every write among them, fails
// the export, closes the journal handle it attached and leaves no file under
// the salvage path, the export removed when the directory sync after its
// rename fails: a step whose error is dropped, a handle or file left open, or
// a failed export that leaves its .tmp- file or an export a crash may undo,
// fails here.
func TestSalvageExportFailingAStepLeavesNoFile(t *testing.T) {
	fj, _, _ := stranded(t)
	s, _ := salvageKey(t)
	jdir := func(dir string) string { return filepath.Join(dir, hex.EncodeToString(salvageJournal[:])) }
	type step struct {
		name string
		fail func(dir string, call []string) bool
	}
	steps := []step{
		{"the parent's sync", func(dir string, c []string) bool { return c[0] == "syncdir" && c[1] == dir }},
		{"the create", func(_ string, c []string) bool { return c[0] == "create" }},
		{"the file's sync", func(_ string, c []string) bool { return c[0] == "sync" }},
		{"the close", func(_ string, c []string) bool { return c[0] == "close" }},
		{"the rename", func(_ string, c []string) bool { return c[0] == "rename" }},
		{"the directory's sync after the rename", func(dir string, c []string) bool { return c[0] == "syncdir" && c[1] == jdir(dir) }},
	}
	// nthWrite fails the export's nth write: the header's, each record's head
	// and body, and the end record's head and body.
	nthWrite := func(nth int) func(string, []string) bool {
		n := 0
		return func(_ string, c []string) bool {
			if c[0] == "write" {
				n++
			}
			return c[0] == "write" && n == nth
		}
	}
	writes := 0
	count := &engine.FSRecord{Fail: func(call ...string) error {
		if call[0] == "write" {
			writes++
		}
		return nil
	}}
	if err := engine.ExportTag(t.Context(), s, count, fj, salvageJournal, journal.Version{}, strandedTag, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	// The header, a record's head and body, and the end's head and body.
	if writes < 5 {
		t.Fatalf("an export made %d writes, want at least 5", writes)
	}
	for nth := 1; nth <= writes; nth++ {
		steps = append(steps, step{fmt.Sprintf("write %d of %d", nth, writes), nthWrite(nth)})
	}
	for _, c := range steps {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			rec := &engine.FSRecord{Fail: func(call ...string) error {
				if c.fail(dir, call) {
					return syscall.EIO
				}
				return nil
			}}
			j := &keptJournal{Journal: fj}
			if err := engine.ExportTag(t.Context(), s, rec, j, salvageJournal, journal.Version{}, strandedTag, dir); !errors.Is(err, syscall.EIO) {
				t.Errorf("export failing %s: %v, want its EIO", c.name, err)
			}
			if exports, tmps := exportsIn(t, dir); len(exports)+len(tmps) != 0 {
				t.Errorf("export failing %s left %v and %v, want nothing", c.name, exports, tmps)
			}
			made := func(op string) bool {
				return slices.ContainsFunc(rec.Calls(), func(call []string) bool { return call[0] == op })
			}
			// A failed close is never kept, and the recorder closes the file
			// behind it, so that step has nothing to check.
			if c.name != "the close" && made("create") && !made("close") {
				t.Errorf("export failing %s left its file open", c.name)
			}
			if len(j.handles) != 1 {
				t.Fatalf("export failing %s attached %d handles, want 1", c.name, len(j.handles))
			}
			for _, h := range j.handles {
				if err := h.Close(); !errors.Is(err, journal.ErrClosed) {
					t.Errorf("export failing %s: closing its handle again = %v, want ErrClosed, the export having closed it", c.name, err)
				}
			}
		})
	}
}

// keptJournal passes every call to the journal and keeps each handle Share
// gives out, so a test reads the state the export left it in.
type keptJournal struct {
	engine.Journal
	handles []engine.Handle
}

func (j *keptJournal) Share(tag journal.ShareTag, limit int64, floor journal.Version) (engine.Handle, error) {
	h, err := j.Journal.Share(tag, limit, floor)
	if err == nil {
		j.handles = append(j.handles, h)
	}
	return h, err
}

// A journal directory found under the salvage path is used only when it is a
// directory of mode 0700: an export into a wider directory, or through a
// symbolic link, fails here.
func TestSalvageExportRefusesAJournalDirectoryItDidNotMake(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports no directory mode, and a symbolic link needs a privilege")
	}
	j, _, _ := stranded(t)
	s, _ := salvageKey(t)
	for _, c := range []struct {
		name string
		make func(jdir string) error
	}{
		{"of mode 0755", func(jdir string) error {
			if err := os.Mkdir(jdir, 0o755); err != nil {
				return err
			}
			return os.Chmod(jdir, 0o755) // past the umask
		}},
		{"a symbolic link", func(jdir string) error {
			target := filepath.Join(filepath.Dir(jdir), "elsewhere")
			if err := os.Mkdir(target, 0o700); err != nil {
				return err
			}
			return os.Symlink(target, jdir)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			jdir := filepath.Join(dir, hex.EncodeToString(salvageJournal[:]))
			if err := c.make(jdir); err != nil {
				t.Fatal(err)
			}
			err := engine.ExportTag(t.Context(), s, nil, j, salvageJournal, journal.Version{}, strandedTag, dir)
			if err == nil || !strings.Contains(err.Error(), "want a directory of mode") {
				t.Errorf("export into a journal directory %s: %v, want it refused", c.name, err)
			}
			if exports, tmps := exportsIn(t, dir); len(exports)+len(tmps) != 0 {
				t.Errorf("a refused export left %v and %v, want nothing", exports, tmps)
			}
		})
	}
}

// closeFailJournal is a fault around the fake journal: its handles' Close
// fails with EIO.
type closeFailJournal struct{ engine.Journal }

func (j closeFailJournal) Share(tag journal.ShareTag, limit int64, floor journal.Version) (engine.Handle, error) {
	h, err := j.Journal.Share(tag, limit, floor)
	return closeFailHandle{h}, err
}

type closeFailHandle struct{ engine.Handle }

func (h closeFailHandle) Close() error { return errors.Join(h.Handle.Close(), syscall.EIO) }

// A handle whose close fails fails the export before it is made durable, so
// no complete export sits on disk behind a failed one: a close moved after
// the rename leaves the export behind and fails here.
func TestSalvageExportFailingTheHandleCloseLeavesNoFile(t *testing.T) {
	fj, _, _ := stranded(t)
	s, _ := salvageKey(t)
	dir := t.TempDir()
	err := engine.ExportTag(t.Context(), s, nil, closeFailJournal{fj}, salvageJournal, journal.Version{}, strandedTag, dir)
	if !errors.Is(err, syscall.EIO) {
		t.Errorf("export over a failing handle close: %v, want its EIO", err)
	}
	if exports, tmps := exportsIn(t, dir); len(exports)+len(tmps) != 0 {
		t.Errorf("export over a failing handle close left %v and %v, want nothing", exports, tmps)
	}
}

// An export whose journal closes after it attached and before it lists the
// tag's files fails and leaves no file: an empty walk sealed as a whole
// export fails here.
func TestSalvageExportFailsWhenItsJournalClosesFirst(t *testing.T) {
	f := journaltest.New(t)
	if _, err := f.Share(1).WriteAt(t.Context(), journaltest.File(1), 0, []byte("held"), 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Detach(1); err != nil {
		t.Fatal(err)
	}
	s, _ := salvageKey(t)
	dir := t.TempDir()
	// The journal closes at the export's create, after it attached and before
	// it lists the tag's files.
	rec := &engine.FSRecord{Fail: func(call ...string) error {
		if call[0] == "create" {
			f.Shutdown()
		}
		return nil
	}}
	err := engine.ExportTag(t.Context(), s, rec, engine.JournalOf(f.J), salvageJournal, f.Floor(), journaltest.Tag(1), dir)
	if !errors.Is(err, journal.ErrClosed) {
		t.Errorf("export of a journal closed before its files were listed: %v, want ErrClosed", err)
	}
	if exports, tmps := exportsIn(t, dir); len(exports)+len(tmps) != 0 {
		t.Errorf("a failed export left %v and %v, want nothing", exports, tmps)
	}
}

// A context that ends mid-export, as a reopen or Stop ends one, fails the
// export and leaves no file: a read that ignores it fails here.
func TestSalvageExportStopsWhenItsContextEnds(t *testing.T) {
	f := journaltest.New(t)
	if _, err := f.Share(1).WriteAt(t.Context(), journaltest.File(1), 0, []byte("held"), 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Detach(1); err != nil {
		t.Fatal(err)
	}
	s, _ := salvageKey(t)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The context ends at the export's create, before its first read, which
	// the journal's ReadAt checks.
	rec := &engine.FSRecord{Fail: func(call ...string) error {
		if call[0] == "create" {
			cancel()
		}
		return nil
	}}
	err := engine.ExportTag(ctx, s, rec, engine.JournalOf(f.J), salvageJournal, f.Floor(), journaltest.Tag(1), dir)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("export whose context ended before its first read: %v, want context.Canceled", err)
	}
	if exports, tmps := exportsIn(t, dir); len(exports)+len(tmps) != 0 {
		t.Errorf("a failed export left %v and %v, want nothing", exports, tmps)
	}
}
