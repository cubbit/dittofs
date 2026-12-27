package engine_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// The salvage rounds over a fake journal: a stranded tag exported after
// Start serves, sealed by the content wiring's real Salvage over a real
// provider, through a recorder around the real filesystem, then forgotten.

const (
	// leftTag is the tag the rounds' tests leave stranded: no share names it.
	leftTag journal.ShareTag = 77
	// leftHeld is the bytes leftTag holds.
	leftHeld = 8192
	// roundWait bounds a wait for one salvage round in real time.
	roundWait = time.Minute
	// closeWait bounds a Close that joins a cancelled export.
	closeWait = 10 * time.Second
	// failedLog is the message each failed try logs at Warn.
	failedLog = "stranded tag export failed"
)

// faultSalvage is a real Salvage whose NewSeal fails with fail while it is
// set, and waits at hold while that is set, running entered as it reaches
// it: fault injection around the content wiring's own seal.
type faultSalvage struct {
	engine.Salvage
	mu        sync.Mutex
	fail      error
	hold      chan struct{}
	entered   func()
	cancelled func() // run when a held seal sees its context end
}

func (s *faultSalvage) set(fail error) {
	s.mu.Lock()
	s.fail = fail
	s.mu.Unlock()
}

func (s *faultSalvage) NewSeal(ctx context.Context, j journal.JournalID, tag journal.ShareTag, export []byte) (engine.Seal, error) {
	s.mu.Lock()
	fail, hold, entered := s.fail, s.hold, s.entered
	s.hold, s.entered = nil, nil
	s.mu.Unlock()
	if entered != nil {
		entered()
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			s.mu.Lock()
			cancelled := s.cancelled
			s.mu.Unlock()
			if cancelled != nil {
				cancelled()
			}
			return nil, ctx.Err()
		}
	}
	if fail != nil {
		return nil, fail
	}
	return s.Salvage.NewSeal(ctx, j, tag, export)
}

// salvageRig is a starter whose engine runs the salvage rounds into dir,
// with leftTag stranded in its fake journal.
type salvageRig struct {
	*starter
	dir     string
	master  []byte
	salvage *faultSalvage
	rec     *engine.FSRecord
	armed   <-chan struct{}

	mu    sync.Mutex
	check error // what the path check answers
}

func newSalvageRig(t *testing.T, deps ...func(*engine.Deps)) *salvageRig {
	t.Helper()
	s, master := salvageKey(t)
	r := &salvageRig{dir: t.TempDir(), master: master, salvage: &faultSalvage{Salvage: s}, rec: &engine.FSRecord{}}
	r.starter = newStarter(t, withStartDeps(func(d *engine.Deps) {
		d.SalvagePath = r.dir
		d.Salvage = r.salvage
		d.SalvageCheck = func(string, []string) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.check
		}
		for _, f := range deps {
			f(d)
		}
	}))
	r.e.RecordSalvage(r.rec)
	r.leaveTag(t, leftTag, leftHeld, 0)
	return r
}

func (r *salvageRig) setCheck(err error) {
	r.mu.Lock()
	r.check = err
	r.mu.Unlock()
}

// begin starts the engine and waits for the first salvage round to end.
func (r *salvageRig) begin(t *testing.T) {
	t.Helper()
	r.armed = r.clock.Armed(engine.SalvageRetry)
	if err := r.start(t); err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.closeAtEnd(t)
	r.wait(t)
}

// wait waits for the salvage loop to wait for its next round.
func (r *salvageRig) wait(t *testing.T) {
	t.Helper()
	select {
	case <-r.armed:
	case <-time.After(roundWait):
		t.Fatalf("no salvage round ended within %v", roundWait)
	}
}

// next runs the next salvage round to its end. Armed matches the timer by
// its duration alone, so the rig relies on arming no other 30 s timer: it
// has no unsuitable or fenced journal and no failed group commit.
func (r *salvageRig) next(t *testing.T) {
	t.Helper()
	r.armed = r.clock.Armed(engine.SalvageRetry)
	r.clock.Advance(engine.SalvageRetry)
	r.wait(t)
}

// raised is stranded_export_failed naming leftTag, if Stats raises it.
func (r *salvageRig) raised() (engine.Condition, bool) {
	for _, c := range r.e.Stats().Node.Conditions {
		if c.Name == "stranded_export_failed" && strings.HasSuffix(c.Subject.Name, fmt.Sprintf("tag %d", leftTag)) {
			return c, true
		}
	}
	return engine.Condition{}, false
}

// held is the bytes leftTag holds in the journal.
func (r *salvageRig) held() int64 { return r.j.FakeJournal.Stats().Shares[leftTag].HeldBytes }

// exports is the export files under the salvage path, and every other file.
func (r *salvageRig) exports(t *testing.T) (exports, other []string) {
	t.Helper()
	err := filepath.WalkDir(r.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(p, ".salvage") {
			exports = append(exports, p)
		} else {
			other = append(other, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return exports, other
}

// The first round begins once Start has served the shares and runs while
// they serve; the tag's export holds all its bytes, and Forget reaches the
// journal only once the export's file is synced, renamed and its directory
// synced. The tag then holds nothing and no condition stands. An export run
// before the shares serve, or a Forget before the export is durable, fails
// here.
func TestSalvageExportsAfterServingThenForgets(t *testing.T) {
	r := newSalvageRig(t)
	served := make(chan error, 1)
	release := make(chan struct{})
	r.salvage.hold, r.salvage.entered = release, func() { served <- r.e.BindingOf(r.one.ID) }
	var mu sync.Mutex
	var atForget [][]string
	r.j.onForget = func(journal.ShareTag) {
		mu.Lock()
		atForget = r.rec.Calls()
		mu.Unlock()
	}

	if err := r.start(t); err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.closeAtEnd(t)
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("the export began with share one unserved (%v), want it served first", err)
		}
	case <-time.After(roundWait):
		t.Fatal("the export did not begin")
	}
	if err := r.write(t, r.one.ID); err != nil {
		t.Errorf("a write while the export is held: %v, want it served", err)
	}
	if r.j.called(fmt.Sprintf("forget %d", leftTag)) {
		t.Fatal("Forget reached the journal while the export was held")
	}
	close(release)
	eventually(t, "Forget reached the journal after the export", func() bool {
		return r.j.called(fmt.Sprintf("forget %d", leftTag)) && r.held() == 0
	})
	mu.Lock()
	defer mu.Unlock()
	at := func(op string, path func(string) bool) int {
		return slices.IndexFunc(atForget, func(c []string) bool { return c[0] == op && path(c[len(c)-1]) })
	}
	tmp := func(p string) bool { return strings.Contains(filepath.Base(p), ".tmp-") }
	fileSync, rename := at("sync", tmp), at("rename", func(p string) bool { return strings.HasSuffix(p, ".salvage") })
	dirSync := slices.IndexFunc(atForget, func(c []string) bool {
		return c[0] == "syncdir" && rename >= 0 && c[1] == filepath.Dir(atForget[rename][2])
	})
	if fileSync < 0 || rename < fileSync || dirSync < rename {
		t.Fatalf("the filesystem calls before Forget %v: file sync at %d, rename at %d, directory sync at %d; want them in that order, all before Forget", atForget, fileSync, rename, dirSync)
	}

	exports, other := r.exports(t)
	if len(exports) != 1 || len(other) != 0 {
		t.Fatalf("the salvage path holds the exports %v and the files %v, want one export and nothing else", exports, other)
	}
	b, err := os.ReadFile(exports[0])
	if err != nil {
		t.Fatal(err)
	}
	x, err := readExport(b, r.master)
	if err != nil {
		t.Fatalf("read the export: %v", err)
	}
	var n int64
	for _, rec := range x.records {
		n += int64(len(rec.plain))
	}
	if x.tag != uint32(leftTag) || n != leftHeld {
		t.Errorf("the export holds tag %d with %d bytes, want tag %d with %d", x.tag, n, leftTag, leftHeld)
	}
	if got := r.held(); got != 0 {
		t.Errorf("tag %d holds %d bytes after its Forget, want 0", leftTag, got)
	}
	if c, ok := r.raised(); ok {
		t.Errorf("stranded_export_failed raised after the export succeeded: %v", c)
	}
}

// Each failed export, its cause the refusal, raises stranded_export_failed
// naming the tag while its bytes stay held and Forget is never called, and
// leaves no partial file; once fixed while serving, the next round exports
// and forgets it and the condition goes, with no restart. A failure that
// forgets the tag, a condition latched past the fix, or a refusal kept past
// a fix that a round should check again fails here.
func TestSalvageFailedExportRaisesAndRetries(t *testing.T) {
	errFull := fmt.Errorf("an injected full device: %w", syscall.ENOSPC)
	errNoKey := fmt.Errorf("an injected missing master key: %w", keys.ErrMaterialUnavailable)
	errUnchecked := errors.New("an injected refusal: the path cannot be checked")
	errSync := fmt.Errorf("an injected failed directory sync: %w", syscall.EIO)
	for _, c := range []struct {
		name  string
		cause error
		fail  func(r *salvageRig, err error) // nil err fixes the fault
	}{
		{"refused path, checked again", errUnchecked, func(r *salvageRig, err error) { r.setCheck(err) }},
		{"full device", errFull, func(r *salvageRig, err error) {
			if err == nil {
				r.rec.Fail = nil
				return
			}
			r.rec.Fail = func(call ...string) error {
				if call[0] == "create" {
					return err
				}
				return nil
			}
		}},
		{"no master key", errNoKey, func(r *salvageRig, err error) { r.salvage.set(err) }},
		// A crash between the rename and the directory sync leaves a file the
		// sync never made durable: the export fails and removes it.
		{"directory sync after the rename", errSync, func(r *salvageRig, err error) {
			if err == nil {
				r.rec.Fail = nil
				return
			}
			renamed := false // latched: every later directory sync fails until the fix
			r.rec.Fail = func(call ...string) error {
				switch call[0] {
				case "rename":
					renamed = true
				case "syncdir":
					if renamed {
						return err
					}
				}
				return nil
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSalvageRig(t)
			c.fail(r, c.cause)
			r.begin(t)

			cond, ok := r.raised()
			if !ok || !errors.Is(cond.Cause, c.cause) {
				t.Fatalf("stranded_export_failed %v (raised %v), want it raised with cause %v", cond, ok, c.cause)
			}
			if got := r.held(); got != leftHeld {
				t.Errorf("tag %d holds %d bytes while its export fails, want %d", leftTag, got, leftHeld)
			}
			if r.j.called(fmt.Sprintf("forget %d", leftTag)) {
				t.Error("Forget reached the journal though the export failed")
			}
			if exports, other := r.exports(t); len(exports)+len(other) != 0 {
				t.Errorf("a failed export left %v and %v under the salvage path, want nothing", exports, other)
			}
			if err := r.write(t, r.one.ID); err != nil {
				t.Errorf("a write while the export fails: %v, want it served", err)
			}

			// The write above armed timers of its own, so the round is
			// waited for by its outcome, the clock moved a round at a time.
			c.fail(r, nil)
			eventually(t, "the fixed export retried, the tag forgotten and the condition clear", func() bool {
				r.clock.Advance(engine.SalvageRetry)
				_, raised := r.raised()
				return !raised && r.held() == 0
			})
		})
	}
}

// A path refused for sharing a journal's storage, and an unset one, are not
// checked again by a round: each keeps failing the export, the tag held,
// until a restart checks the path again. A round that clears either fails
// here.
func TestSalvageKeepsAStartRefusal(t *testing.T) {
	for _, c := range []struct {
		name string
		deps func(*engine.Deps)
		set  func(*salvageRig)
	}{
		{"shared storage", nil, func(r *salvageRig) { r.setCheck(engine.SharedRefusal(errors.New("an injected shared device"))) }},
		{"unset", func(d *engine.Deps) { d.SalvagePath = "" }, func(*salvageRig) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var deps []func(*engine.Deps)
			if c.deps != nil {
				deps = append(deps, c.deps)
			}
			r := newSalvageRig(t, deps...)
			c.set(r)
			r.begin(t)
			r.setCheck(nil)
			r.next(t)
			if _, ok := r.raised(); !ok {
				t.Error("stranded_export_failed cleared by a round, want the start's refusal kept")
			}
			if got := r.held(); got != leftHeld {
				t.Errorf("tag %d holds %d bytes, want %d", leftTag, got, leftHeld)
			}
		})
	}
}

// A Forget refused after a complete export keeps the condition, its cause
// the Forget's, and the next round retries Forget alone: one export file,
// one attach of the tag. A round that exports the tag again fails here.
func TestSalvageRetriesForgetAlone(t *testing.T) {
	r := newSalvageRig(t)
	forget := fmt.Sprintf("forget %d", leftTag)
	r.j.mu.Lock()
	r.j.fail = map[string]error{forget: journal.ErrHandleOpen}
	r.j.mu.Unlock()
	r.begin(t)

	if cond, ok := r.raised(); !ok || !errors.Is(cond.Cause, journal.ErrHandleOpen) {
		t.Fatalf("stranded_export_failed %v (raised %v), want it raised with the Forget's ErrHandleOpen", cond, ok)
	}
	r.j.mu.Lock()
	r.j.fail = nil
	r.j.mu.Unlock()
	r.next(t)

	if _, ok := r.raised(); ok {
		t.Error("stranded_export_failed still raised after Forget succeeded")
	}
	if got := r.held(); got != 0 {
		t.Errorf("tag %d holds %d bytes after the retried Forget, want 0", leftTag, got)
	}
	exports, _ := r.exports(t)
	attaches := 0
	for _, c := range r.j.shareCalls() {
		if c.tag == leftTag {
			attaches++
		}
	}
	if len(exports) != 1 || attaches != 1 {
		t.Errorf("the tag was exported %d times and attached %d, want one each: Forget retried alone", len(exports), attaches)
	}
}

// A failed export is tried again after a wait that doubles with each failure
// in a row, up to 8 minutes: over the rounds of 24 minutes it is tried 7
// times, never at every round. Retries at every round, or a wait never
// capped, fail here.
func TestSalvageBacksOffFailedExports(t *testing.T) {
	r := newSalvageRig(t)
	r.salvage.set(fmt.Errorf("an injected missing master key: %w", keys.ErrMaterialUnavailable))
	r.begin(t)
	// 30 s apart, to 24 minutes: tries at 0, 30, 90, 210 and 450 s as the
	// wait doubles, then at 930 and 1410 s once it is capped at 8 minutes.
	// Uncapped, the sixth wait of 16 minutes leaves 6 tries.
	const rounds = 48
	for range rounds {
		r.next(t)
	}
	tries := 0
	for _, rec := range r.logs.warnings() {
		if rec.Message == failedLog {
			tries++
		}
	}
	const want = 7
	if tries != want {
		t.Errorf("the failed export was tried %d times over %d rounds, want %d", tries, rounds+1, want)
	}
}

// With no Salvage, as the composition root passes until offload is on, the
// stranded tag is never attached, exported or forgotten, and no
// stranded_export_failed is raised, however many rounds' worth of time
// passes: the node acts as before the salvage rounds. A loop run without a
// Salvage fails here.
func TestNoSalvageLeavesStrandedTagsHeld(t *testing.T) {
	r := newSalvageRig(t, func(d *engine.Deps) { d.Salvage = nil })
	armed := r.clock.Armed(engine.SalvageRetry)
	if err := r.start(t); err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.closeAtEnd(t)
	// No round ever runs, so no event marks its absence.
	select {
	case <-armed:
		t.Fatal("a salvage round ran with no Salvage")
	case <-time.After(200 * time.Millisecond): // bounded wait is the assertion
	}
	r.clock.Advance(10 * engine.SalvageRetry)

	if _, ok := r.raised(); ok {
		t.Error("stranded_export_failed raised with no Salvage")
	}
	if got := r.held(); got != leftHeld {
		t.Errorf("tag %d holds %d bytes, want %d held as before", leftTag, got, leftHeld)
	}
	for _, c := range r.j.shareCalls() {
		if c.tag == leftTag {
			t.Error("the stranded tag was attached with no Salvage")
		}
	}
	if r.j.called(fmt.Sprintf("forget %d", leftTag)) {
		t.Error("the stranded tag was forgotten with no Salvage")
	}
	if exports, other := r.exports(t); len(exports)+len(other) != 0 {
		t.Errorf("the salvage path holds %v and %v with no Salvage, want nothing", exports, other)
	}
}

// Close while an export is held cancels it and returns: the loop and the
// export's handle are joined before the journal closes (newStarter's
// profiler fails a leak), and Forget is never called.
func TestCloseCancelsAHeldExport(t *testing.T) {
	r := newSalvageRig(t)
	entered := make(chan struct{})
	var closedFirst, sawCancel atomic.Bool
	r.salvage.hold, r.salvage.entered = make(chan struct{}), func() { close(entered) }
	r.salvage.cancelled = func() {
		sawCancel.Store(true)
		closedFirst.Store(r.j.called("close journal"))
	}
	if err := r.start(t); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(roundWait):
		t.Fatal("the export did not begin")
	}
	// A loop the cancel does not reach holds Close until its bound.
	ctx, cancel := context.WithTimeout(t.Context(), closeWait)
	defer cancel()
	if err := r.e.Close(ctx); err != nil {
		t.Fatalf("Close with an export held: %v, want the export cancelled and joined", err)
	}
	if !sawCancel.Load() {
		t.Error("the held export never saw its context end, want Close to cancel it")
	}
	if closedFirst.Load() {
		t.Error("the journal closed before the held export saw its cancel, want the loop joined first")
	}
	if r.j.called(fmt.Sprintf("forget %d", leftTag)) {
		t.Error("Forget reached the journal after Close cancelled the export")
	}
}

// A journal whose open is retried: its tags reach the rounds once it
// attaches, a tag whose export fails holds back no other, and what a crash
// left in its directory is swept in its first round, though the rounds began
// before it opened. A sweep marked done for every journal at the first
// round, a late attach that hands the rounds no tags, or a round that stops
// at the first failed tag, fails here.
func TestSalvageOfALateJournalTriesEveryTag(t *testing.T) {
	o := &openScript{answers: []error{unsuitable()}}
	r := newSalvageRig(t, func(d *engine.Deps) {
		inner := d.Open
		d.Open = func(ctx context.Context, dir string, floor journal.Version, expect journal.JournalID, marks []entity.SyncMark) (engine.Journal, error) {
			if err := o.next(); err != nil {
				return nil, err
			}
			return inner(ctx, dir, floor, expect, marks)
		}
	})
	r.leaveTag(t, leftTag-1, leftHeld, 0)
	r.leaveTag(t, leftTag+1, leftHeld, 0)
	r.rec.Fail = func(call ...string) error {
		if call[0] == "rename" && strings.Contains(call[2], fmt.Sprintf("tag-%d-", leftTag)) {
			return syscall.ENOSPC
		}
		return nil
	}
	tmp := filepath.Join(r.dir, hex.EncodeToString(r.id[:]), ".tmp-cut-short")
	if err := errors.Join(os.Mkdir(filepath.Dir(tmp), 0o700), os.WriteFile(tmp, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := r.start(t); err != nil {
		t.Fatal(err)
	}
	r.closeAtEnd(t)
	eventually(t, "the other two tags exported and forgotten", func() bool {
		r.clock.Advance(engine.SalvageRetry)
		sh := r.j.FakeJournal.Stats().Shares
		return sh[leftTag-1].HeldBytes == 0 && sh[leftTag+1].HeldBytes == 0
	})
	if _, ok := r.raised(); !ok || r.held() != leftHeld {
		t.Errorf("tag %d: raised %v, holds %d bytes; want its failed export raised and its bytes held", leftTag, ok, r.held())
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temporary file a crash left: stat %v, want it removed once its journal opened", err)
	}
}

// The sweep waits for an accepted path, and then takes only this node's
// journals' directories: a .tmp- file left while the path is refused is
// removed by the first round that accepts it, and one under another
// journal's directory, an export of another node in flight, stays. A sweep
// marked done by a refused round, or one over every directory under the
// path, fails here.
func TestSalvageSweepsOnlyItsJournalsOnceThePathIsTaken(t *testing.T) {
	r := newSalvageRig(t)
	r.setCheck(errors.New("an injected refusal: the path cannot be checked"))
	own := filepath.Join(r.dir, hex.EncodeToString(r.id[:]), ".tmp-cut-short")
	other := filepath.Join(r.dir, hex.EncodeToString([]byte("another journal!")), ".tmp-in-flight")
	for _, name := range []string{own, other} {
		if err := errors.Join(os.Mkdir(filepath.Dir(name), 0o700), os.WriteFile(name, nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	r.begin(t)
	if _, err := os.Stat(own); err != nil {
		t.Fatalf("the temporary file while the path is refused: stat %v, want it left", err)
	}

	r.setCheck(nil)
	eventually(t, "the tag exported once the path is taken", func() bool {
		r.clock.Advance(engine.SalvageRetry)
		return r.held() == 0
	})
	if _, err := os.Stat(own); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("this journal's temporary file once the path is taken: stat %v, want it removed", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("another journal's temporary file: stat %v, want it left", err)
	}
}

// The sweep checks the directory's type as the export does: a journal's name
// under the path that is a symbolic link, here to a directory holding a .tmp-
// file, is not swept, so the file stays. A sweep that lists whatever the name
// resolves to fails here.
func TestSalvageSweepLeavesALinkedDirectory(t *testing.T) {
	r := newSalvageRig(t)
	elsewhere := t.TempDir()
	kept := filepath.Join(elsewhere, ".tmp-x")
	if err := os.WriteFile(kept, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(r.dir, hex.EncodeToString(r.id[:]))); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("a symbolic link needs a privilege here")
		}
		t.Fatal(err)
	}
	r.begin(t)
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the .tmp- file under the linked directory after the first round: stat %v, want it left", err)
	}
}
