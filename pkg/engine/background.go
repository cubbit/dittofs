package engine

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// conditionStrandedExportFailed is RFC 25 §3.9's condition for a stranded
// tag whose salvage export, or the Forget after it, failed: raised on the
// node, naming the tag, while the tag still holds bytes (RFC 1 §3, RFC 8
// §11.1).
const conditionStrandedExportFailed = "stranded_export_failed"

// The salvage rounds' timing (RFC 8 §2.5 step 5): a round every
// salvageRetry, and a tag whose export failed tried again after a wait that
// doubles with each failure in a row, from salvageRetry to salvageRetryMax.
//
// decision: a failed export waits longer each time it fails again, since
// each try draws a salvage key and uses one wrap of the master key, a round
// trip to the key service where it lives there. salvageRetryMax bounds how
// long a fixed path or key waits for its next try with no restart. Shorten
// it if operators find the wait after a fix too long.
const (
	salvageRetry    = 30 * time.Second
	salvageRetryMax = 8 * time.Minute
)

// strandedTag is one stranded tag the salvage rounds have yet to export and
// forget. The fields are guarded by the engine's mu.
type strandedTag struct {
	err      error         // why the last try failed; nil before the first
	exported bool          // the export is complete and durable: only Forget is owed
	wait     time.Duration // the wait after the last failure, doubled by the next
	next     time.Duration // the clock's Elapsed before which the tag is not tried
}

// salvageJob is one stranded tag a round tries.
type salvageJob struct {
	dir string
	j   Journal
	id  journal.JournalID
	tag journal.ShareTag
	st  *strandedTag
}

// checkSalvage checks Deps.SalvagePath against every device: unset, refused
// or nil when it may take exports.
func (e *Engine) checkSalvage() error {
	if e.d.SalvagePath == "" {
		return errSalvageUnset
	}
	if e.d.SalvageCheck != nil {
		return e.d.SalvageCheck(e.d.SalvagePath, e.d.Devices)
	}
	return checkSalvagePath(e.d.SalvagePath, e.d.Devices, salvagePathID)
}

// salvageLoop runs a salvage round at once and then every salvageRetry
// until Close cancels it. It runs only once Start has served the shares.
//
// ponytail: a tag whose export completed but whose Forget never ran, as a
// crash between the two leaves it, is exported again at the next start,
// beside the first export. Reuse a complete export of the same journal and
// tag if operators find the duplicates confusing.
func (e *Engine) salvageLoop() {
	defer e.retrying.wg.Done()

	ctx := e.retrying.ctx
	s := salvager{seal: e.d.Salvage, fsys: e.salvageFS}
	swept := map[journal.JournalID]bool{}

	for {
		e.salvageRound(ctx, s, swept)

		select {
		case <-e.d.Clock.After(salvageRetry):
		case <-ctx.Done():
			return
		}
	}
}

// salvageRound exports each stranded tag that is due and forgets it once its
// export is durable (RFC 1 §3). A refusal of the path kept from Start fails
// every export, except that one which may since have cleared is checked
// again first. The first round whose path is taken removes the .tmp- files a
// crash left in the directories of the open journals not yet in swept, and
// adds them to it, so a journal that opens later is swept in its first round.
func (e *Engine) salvageRound(ctx context.Context, s salvager, swept map[journal.JournalID]bool) {
	now := e.d.Clock.Elapsed()

	e.mu.Lock()
	refused := e.salvageRefused
	var jobs []salvageJob
	var ids []journal.JournalID
	for _, vl := range e.journals {
		ids = append(ids, journal.JournalID(vl.open.journal))
		for tag, st := range e.stranded[vl.open.dir] {
			if st.next <= now {
				jobs = append(jobs, salvageJob{dir: vl.open.dir, j: vl.j, id: journal.JournalID(vl.open.journal), tag: tag, st: st})
			}
		}
	}
	e.mu.Unlock()

	// decision: an unset path, or one sharing a journal's storage, is not
	// checked again: neither changes while the node runs, since both come
	// from the bootstrap and its mounts, so the fix is a restart. Check them
	// too if a path can be set, or a mount moved, without one.
	//
	// ponytail: the check stats the path and reads the mounts with no
	// timeout, so a hung salvage mount holds the loop, and Close then waits
	// for its stop bound and reports the loop stuck, as Start's check does at
	// start. Run the check under a timeout counted as a refusal if a hung
	// mount is seen.
	var shared salvageShared
	if len(jobs) > 0 && refused != nil && !errors.Is(refused, errSalvageUnset) && !errors.As(refused, &shared) {
		refused = e.checkSalvage()
		e.mu.Lock()
		e.salvageRefused = refused
		e.mu.Unlock()
	}

	if refused == nil {
		ids = slices.DeleteFunc(ids, func(id journal.JournalID) bool { return swept[id] })
		e.sweepSalvage(ids)
		for _, id := range ids {
			swept[id] = true
		}
	}

	slices.SortFunc(jobs, func(a, b salvageJob) int {
		return cmp.Or(strings.Compare(a.dir, b.dir), cmp.Compare(a.tag, b.tag))
	})

	for _, jb := range jobs {
		err := e.salvageTag(ctx, s, jb, refused)
		if ctx.Err() != nil {
			return
		}
		e.salvaged(jb, err)
	}
}

// salvageTag exports jb's tag, unless an earlier round did, and forgets it,
// failing with refused, the path's refusal, when that is set. A tag that no
// longer holds anything needs neither.
func (e *Engine) salvageTag(ctx context.Context, s salvager, jb salvageJob, refused error) error {
	st := jb.j.Stats()

	// The export walks the files the journal lists under the tag, and a file
	// recovery found under two tags is listed under its first alone, so the
	// other tag's export would miss it and its Forget drop it (RFC 1 §3).
	//
	// ponytail: holds both tags of such a file, with every other file under
	// them, since nothing forgets a stranded tag unexported. A third tag of the
	// file is not named by the journal and is not caught: the journal naming
	// every tag of a file would close it.
	for _, c := range st.TagConflicts {
		if slices.Contains(c.Tags[:], jb.tag) {
			return fmt.Errorf("engine: salvage tag %d: file %x is held under tags %d and %d, so an export would miss it: the tag stays held", jb.tag, c.File.Bytes(), c.Tags[0], c.Tags[1])
		}
	}

	if _, held := st.Shares[jb.tag]; !held {
		e.d.Logger.Debug("stranded tag holds nothing: no salvage", "journal", hex.EncodeToString(jb.id[:]), "tag", jb.tag)
		return nil
	}

	e.mu.Lock()
	exported := jb.st.exported
	e.mu.Unlock()

	if !exported {
		if refused != nil {
			return refused
		}

		// A handle that writes nothing needs no floor.
		if err := s.export(ctx, jb.j, jb.id, journal.Version{}, jb.tag, e.d.SalvagePath); err != nil {
			return err
		}

		e.mu.Lock()
		jb.st.exported = true
		e.mu.Unlock()
	}

	if err := jb.j.Forget(ctx, jb.tag); err != nil {
		return fmt.Errorf("engine: salvage tag %d: exported, then Forget: %w", jb.tag, err)
	}

	return nil
}

// salvaged records the outcome of jb's try: done, the tag leaves the rounds;
// failed, it is tried again after its backoff.
func (e *Engine) salvaged(jb salvageJob, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err == nil {
		// A reopen of the device since replaced its list: the entry is gone.
		if m := e.stranded[jb.dir]; m[jb.tag] == jb.st {
			delete(m, jb.tag)
		}

		e.d.Logger.Info("stranded tag salvaged", "journal", hex.EncodeToString(jb.id[:]), "tag", jb.tag)

		return
	}

	jb.st.err = err
	jb.st.wait = min(max(2*jb.st.wait, salvageRetry), salvageRetryMax)
	jb.st.next = e.d.Clock.Elapsed() + jb.st.wait

	e.d.Logger.Warn("stranded tag export failed", "journal", hex.EncodeToString(jb.id[:]), "tag", jb.tag, "retry_in", jb.st.wait, "err", err)
}

// sweepSalvage removes every .tmp- file in the directories of journals ids
// under the salvage path, which an export a crash cut short left. Only this
// node's journals are swept, so another's export in flight is left alone. A
// failure is logged and leaves the file for the next start.
func (e *Engine) sweepSalvage(ids []journal.JournalID) {
	for _, id := range ids {
		jdir := filepath.Join(e.d.SalvagePath, hex.EncodeToString(id[:]))

		// decision: a directory the export would refuse is not swept, and the
		// journal is still counted swept: the sweep clears what an export of an
		// earlier process left, and no export writes into a refused directory,
		// so it holds none of those; each export there fails and raises
		// stranded_export_failed instead. Sweep it too if an export ever writes
		// into a refused directory.
		if err := checkSalvageDir(e.salvageFS, jdir); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				e.d.Logger.Warn("salvage sweep: directory refused", "dir", jdir, "err", err)
			}

			continue
		}

		// ponytail: the check and the listing are two calls on the name, so a
		// swap of the directory between them is not caught; hold it with
		// os.Root if the salvage path is ever not operator-owned.
		entries, err := e.salvageFS.ReadDir(jdir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				e.d.Logger.Warn("salvage sweep: list the temporary files", "dir", jdir, "err", err)
			}

			continue
		}

		for _, ent := range entries {
			if !strings.HasPrefix(ent.Name(), ".tmp-") {
				continue
			}

			name := filepath.Join(jdir, ent.Name())
			if err := e.salvageFS.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
				e.d.Logger.Warn("salvage sweep: remove a temporary file", "file", name, "err", err)
			}
		}
	}
}

// strandedFailure is one stranded tag whose last try failed.
type strandedFailure struct {
	tag journal.ShareTag
	err error
}

// salvageFailures is each device's stranded tags whose last try failed. The
// caller holds mu.
func (e *Engine) salvageFailures() map[string][]strandedFailure {
	out := map[string][]strandedFailure{}

	for dir, m := range e.stranded {
		for tag, st := range m {
			if st.err != nil {
				out[dir] = append(out[dir], strandedFailure{tag, st.err})
			}
		}
	}

	return out
}

// strandedConditions is stranded_export_failed for each of failed whose tag
// still holds bytes in st, the journal id's snapshot on node, in tag order:
// derived from the latest try each time it is read, never latched.
func strandedConditions(failed []strandedFailure, st journal.Stats, node entity.NodeID, id journal.JournalID) []Condition {
	slices.SortFunc(failed, func(a, b strandedFailure) int { return cmp.Compare(a.tag, b.tag) })

	var out []Condition

	for _, f := range failed {
		sh, held := st.Shares[f.tag]
		if !held {
			continue
		}

		out = append(out, Condition{
			Name:    conditionStrandedExportFailed,
			Subject: Subject{Scope: ScopeNode, ID: hex.EncodeToString(node[:]), Name: fmt.Sprintf("journal %s tag %d", hex.EncodeToString(id[:]), f.tag)},
			Cause:   f.err,
			Detail:  fmt.Sprintf("the stranded tag's salvage export failed and is retried while serving; the tag holds %d bytes until it succeeds", sh.HeldBytes),
		})
	}

	return out
}

// Salvages reports whether the engine runs the salvage rounds: whether the
// root passed it a Salvage.
//
// decision: reachable only from tests, so the node's test can pin that a
// default node, offload off, runs no salvage; no interface pins it. Drop it
// once Stats shows whether the rounds run.
func (e *Engine) Salvages() bool { return e.d.Salvage != nil }
