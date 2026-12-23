package integration

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// txnKeys is what the final attempt of one committed transaction wrote, by
// class: an overwrite record (existence), a watched file's record (size, and
// files counts them), a journal's sync mark (marks), or any key that is not an
// overwrite record (other, a file record and a sync mark included). straddled
// says the record was emptied while the transaction was under way.
type txnKeys struct {
	existence, size, marks, other bool
	files                         int
	straddled                     bool
}

// txnRecord passes every call through to the store's kv.KV and records, for
// each Update that committed, whether its final attempt wrote an existence key
// (an overwrite record, F‖share‖file‖ov), a size key (the file record,
// F‖share‖file, of a watched file once watch was called), a sync mark key
// (J‖journal‖sm‖stream), only other keys, or
// several of them. Earlier attempts the backend retried count for nothing. It
// answers nothing in the store's place: it is the pass-through record a test
// may assert on, beside kv.Counting.
//
// decision: a transaction is classified by its keys' prefixes, from the key
// layout of pkg/metadata/kv/keys; a change of that layout must change
// existenceKey, sizeKey and syncMarkKey, or every transaction reads as the
// storm's. Only the overwrite record marks an existence commit: a chmod writes
// the share's version floor (S‖share‖vf) too, so that key would count every
// chmod as the engine's. Only the file record marks a size commit: the sync
// marks of a journal (J‖journal‖sm) and the open generation it reads are not
// sizes.
type txnRecord struct {
	kv.KV

	now func() time.Time // nil: time.Now

	mu       sync.Mutex
	recorded []txnKeys
	began    []time.Time            // when each recorded transaction began, by index
	watched  map[entity.FileID]bool // nil: every file record is a size
	drains   int                    // how many times the record was emptied
}

// clock is the record's time: now, or the wall clock.
func (r *txnRecord) clock() time.Time {
	if r.now != nil {
		return r.now()
	}

	return time.Now()
}

// recordTxn notes the keys one attempt of a transaction writes.
type recordTxn struct {
	kv.Txn

	seen    *txnKeys
	watched map[entity.FileID]bool
}

func (t recordTxn) Set(key, value []byte) error {
	t.note(key)

	return t.Txn.Set(key, value)
}

func (t recordTxn) Delete(key []byte) error {
	t.note(key)

	return t.Txn.Delete(key)
}

func (t recordTxn) note(key []byte) {
	switch {
	case existenceKey(key):
		t.seen.existence = true
	case sizeKey(key) && (t.watched == nil || t.watched[fileOf(key)]):
		t.seen.size, t.seen.other = true, true
		t.seen.files++
	case syncMarkKey(key):
		t.seen.marks, t.seen.other = true, true
	default:
		t.seen.other = true
	}
}

// watch makes only the records of ids sizes from now on, so a file record
// the store writes for another reason, a directory's fold or a file the
// benchmark does not write, reads as other. Transactions recorded before stay
// as they were classified.
func (r *txnRecord) watch(ids []entity.FileID) {
	watched := make(map[entity.FileID]bool, len(ids))
	for _, id := range ids {
		watched[id] = true
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.watched = watched
}

func (r *txnRecord) Update(ctx context.Context, fn func(kv.Txn) error) error {
	began := r.clock()

	r.mu.Lock()
	watched, drains := r.watched, r.drains
	r.mu.Unlock()

	var seen txnKeys

	err := r.KV.Update(ctx, func(t kv.Txn) error {
		seen = txnKeys{}

		return fn(recordTxn{Txn: t, seen: &seen, watched: watched})
	})
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	seen.straddled = r.drains != drains
	r.recorded = append(r.recorded, seen)
	r.began = append(r.began, began)

	return nil
}

// takeTxns returns the transactions committed since the last take or
// takeTxns, in commit order, and resets the record.
func (r *txnRecord) takeTxns() []txnKeys {
	recorded, _ := r.takeTimed()

	return recorded
}

// takeTimed is takeTxns with when each transaction began.
func (r *txnRecord) takeTimed() ([]txnKeys, []time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()

	recorded, began := r.recorded, r.began
	r.recorded, r.began = nil, nil
	r.drains++

	return recorded, began
}

// existenceCommit is one existence commit of a window: how many watched files
// it wrote and when its transaction began, from the window's start. The time is
// reported in failure and log messages, never checked.
type existenceCommit struct {
	files int
	at    time.Duration
}

func (c existenceCommit) String() string {
	return fmt.Sprintf("%d files at %v", c.files, c.at)
}

// window runs wait as a measurement window and returns the watched files'
// existence commits of it, with how long it lasted. The clock starts before the
// record is emptied, so that length covers every commit counted.
func (r *txnRecord) window(wait func()) (commits []existenceCommit, took time.Duration) {
	start := r.clock()

	r.takeTxns()
	wait()

	txns, began := r.takeTimed()
	for i, t := range txns {
		if counted(t) {
			commits = append(commits, existenceCommit{files: t.files, at: began[i].Sub(start)})
		}
	}

	return commits, r.clock().Sub(start)
}

// take returns the committed transactions since the last take, those that
// wrote an existence key (mixed ones included) and those among them that also
// wrote other keys, and resets the record.
func (r *txnRecord) take() (engine, mixed int) {
	return existenceCounts(r.takeTxns())
}

// existenceCounts returns how many of txns wrote an existence key, mixed ones
// included, and how many of those also wrote other keys.
func existenceCounts(txns []txnKeys) (engine, mixed int) {
	for _, t := range txns {
		if t.existence {
			engine++
		}

		if t.existence && t.other {
			mixed++
		}
	}

	return engine, mixed
}

// kindLen is the length of a key's leading kind byte.
const kindLen = 1

// fileRecordLen is the length of F‖share‖file, the file record's key; a key
// under it has a sub-kind byte after.
const fileRecordLen = kindLen + 2*keys.IDLen

// journalKeyLen is the length of J‖journal, a journal record's key prefix;
// the sub-kind byte follows it.
const journalKeyLen = 1 + keys.IDLen

// syncMarkStreamLen is the width of the stream in a sync mark key.
const syncMarkStreamLen = 4

// existenceKey reports whether key is an overwrite record, which only an
// existence commit of an overwrite writes.
func existenceKey(key []byte) bool {
	return len(key) > fileRecordLen && key[0] == keys.KindF && key[fileRecordLen] == keys.FOv
}

// sizeKey reports whether key is a file record, the key that holds the file's
// committed size, which an existence commit of an append writes.
func sizeKey(key []byte) bool {
	return len(key) == fileRecordLen && key[0] == keys.KindF
}

// syncMarkKey reports whether key is a journal's sync mark,
// J‖journal‖sm‖stream, which the group commit writes on an fsync's path. Only
// the whole key counts: writeMarks sets no shorter one (a prefix of it is no
// mark).
func syncMarkKey(key []byte) bool {
	return len(key) == journalKeyLen+1+syncMarkStreamLen && key[0] == keys.KindJ && key[journalKeyLen] == keys.JSm
}

// fileOf is the file ID of a file record, F‖share‖file.
func fileOf(key []byte) entity.FileID {
	return entity.FileID(key[kindLen+keys.IDLen : fileRecordLen])
}

// appendBurstError checks the transactions committed while the files fsyncs
// of an appending burst ran, in a composition whose existence timer cannot
// come due in the window: no transaction may write a watched file's record (a
// size), the existence commit RFC 8 §15.4's B5 forbids on an fsync's path, and
// the marks transactions stay under one per file. It answers how many
// transactions wrote a sync mark, the group commit's marks, and how many wrote
// neither, such as the composition's usage fold, a directory's fold or the
// record of a file the benchmark does not write, which it leaves unbounded.
//
// decision: the marks transactions are the marks wait's, which RFC 8 §15.4's
// B5 row bounds at one per batch or marks write and never one per file. Each
// is one marks write by its own count, so only one per file can fail. The
// others run on no fsync's path, so they are counted apart, not as marks:
// syncAndCommit returns before committing an empty batch, and the folds are
// the only other writers in this composition. A third writer in the
// composition, or an fsync that waits on one of the others, reopens it.
func appendBurstError(txns []txnKeys, files int) (marks, others int, err error) {
	sizes := 0

	for _, t := range txns {
		switch {
		case t.size:
			sizes++
		case t.marks:
			marks++
		default:
			others++
		}
	}

	if sizes > 0 {
		return marks, others, fmt.Errorf(
			"%d transactions wrote a file record, want none: no existence commit on an fsync path",
			sizes,
		)
	}

	if marks >= files {
		return marks, others, fmt.Errorf(
			"%d marks transactions across %d fsyncs, want fewer than %d: never one per file",
			marks,
			files,
			files,
		)
	}

	return marks, others, nil
}

// burstTxnError checks the committed store transactions of one burst, txns,
// that synced synced files or stable writes, against the counts RFC 8 §15.4 derives from
// §5.1 and §5.2: one transaction per batch or marks write, never one per file,
// and at most 1 + conflicting files × log₂ G per batch. splits is the group
// commit's splits in the burst, engine_group_commit_splits_total's growth, and
// splitBound the burst's conflicting files × log₂ G.
//
// decision: how many batches a burst forms depends on when each Sync returns,
// and the engine reports no batch count, so the per batch bound is checked
// through the splits: a batch costs one transaction and one more for each
// split, so 1 + k × log₂ G per batch, summed over the burst's batches, is at
// most k × log₂ G splits, and the transactions less the splits are at most
// the batches and marks writes, which stay under one per file. Only committed
// transactions count, txnRecord's and not kv.Counting's: a split's call fails
// and so does a file failing alone, a call without the marks or a marks write
// that fails, and §5.2 counts none of them. A file failing alone takes one
// from the batches, so this count misses at most one per conflicting file
// and never fails a burst for one per file that the RFC allows. Overturned if the
// engine counts its batches, or if a batch costs another transaction than a
// split's (a key budget cut, which §5.2 bounds on its own).
//
// decision: a caller's splitBound counts each conflicting file once over the
// burst, stricter than the RFC's per batch bound: with no batch count, the
// files of each batch are not known. A file that conflicts, fails alone and
// is retried in a later batch counts in two batches for the RFC, so a burst
// the RFC allows can fail here. Loosened to a per batch count if a bench run
// shows that failure.
func burstTxnError(txns, splits, splitBound, synced int) error {
	if splits > splitBound {
		return fmt.Errorf(
			"%d group commit splits, want at most %d: a batch costs one transaction and "+
				"log₂ G more for each of its conflicting files",
			splits,
			splitBound,
		)
	}

	if txns-splits >= synced {
		return fmt.Errorf(
			"%d store transactions less %d splits across %d synced files, want fewer than %d: "+
				"never one per file",
			txns,
			splits,
			synced,
			synced,
		)
	}

	return nil
}

// existenceCommits returns, for each transaction that wrote a watched file's
// record, how many it wrote: the existence commits of the watched files, one
// entry per transaction, so a round split in two shows as two entries. A
// transaction already under way when the record was emptied is left out, even
// one that lands inside the window: the count may miss one commit at the
// window's start, never count one from before it.
func existenceCommits(txns []txnKeys) []int {
	var files []int

	for _, t := range txns {
		if counted(t) {
			files = append(files, t.files)
		}
	}

	return files
}

// counted is whether t is an existence commit of the watched files that the
// window counts: one that wrote a watched file's record and was not under way
// when the record was emptied.
func counted(t txnKeys) bool {
	return t.size && !t.straddled
}

// windowRounds is how many existence commits a window may count: the round in
// flight when the writes ended and the next, for the files written after its
// take.
const windowRounds = 2

// appendIntervalError checks the shape the existence commits of an
// append-interval window must have for RFC 8 §15.4's at most one per journal
// per existence interval to hold: how many there are, and how many files each
// carries. The spacing of the rounds is between their cut-offs, which the
// engine reports and intervalsOf checks. The commits' starts
// (existenceCommit.at) are read after the round's capture and its journal
// sync, so they are only reported here.
//
// Every burst writes each of the files once, and the engine takes every file
// staged at or before a group commit's first clock reading into that group
// commit, in one transaction since the files fit one batch. When no file went
// an age without a write (widest) each file was written again before the next
// round: a whole round commits all the files. Only the last commit of the
// window, the next round of the files written after the one before it was
// taken, may carry fewer. One with fewer files followed by another is a round
// split in two. The writes end before the window opens and the rounds run one
// after another, so at most two commits count: the round in flight when the
// writes ended and the next, for the files written after its take. A third is
// another round or a split.
//
// When the engine's cut-offs pair with the commits (spans, from roundSpans),
// each commit's file count is checked against the files its cut-off must and
// may take, which holds however long a file went between writes: a round split
// in two carries fewer than its cut-off must take, and the commit after it more
// than it may. On a slow host a file can go an age or more between two writes,
// and a round then legally misses it. The pairing holds only while each
// commit carries the whole batch its span reported: a batch split under one
// span (a conflict or a timeout halves it) is several store transactions, and
// then the check falls back to the file counts below.
//
// decision: with no cut-offs to pair (spans nil), the check is on file counts,
// not on the commits' starts: a start is read when the store transaction
// begins, after the journal sync of its batch, which under the bench's load can
// take a large part of an age, so a split and the next round cannot be told
// apart by time. widest below the age does not prove the margin of the cut-off,
// since a write reads its clock before it is written, so the check fails closed
// and widest only picks the message. A commit under way when the record was
// emptied is not counted (straddled), so a round split by a store that timed
// out, whose batch is halved, or by a file retried alone, can show here as one
// partial commit that passes.
func appendIntervalError(
	commits []existenceCommit,
	files int,
	spans []roundSpan,
	widest, age time.Duration,
) error {
	for i, c := range commits {
		if spans != nil && c.files != spans[i].files {
			spans = nil
		}
	}

	if spans != nil {
		for i, c := range commits {
			if c.files < spans[i].least || c.files > spans[i].most {
				return fmt.Errorf(
					"existence commits %v: commit %d carries %d of %d files, want %d to %d, "+
						"the files its cut-off must and may take: a round split in two",
					commits, i+1, c.files, files, spans[i].least, spans[i].most,
				)
			}
		}
	}

	for i := 0; spans == nil && i+1 < len(commits); i++ {
		if commits[i].files >= files {
			continue
		}

		if widest >= age {
			return fmt.Errorf(
				"existence commits %v: commit %d carries %d of %d files, but a file went %v "+
					"between two writes, not under the existence age %v, so a round may miss it "+
					"and a split cannot be told apart",
				commits, i+1, commits[i].files, files, widest, age,
			)
		}

		return fmt.Errorf(
			"existence commits %v, want at most one per existence interval: commit %d carries "+
				"%d of %d files and another follows it, a round split in two",
			commits, i+1, commits[i].files, files,
		)
	}

	if len(commits) > windowRounds {
		return fmt.Errorf(
			"existence commits %v, want at most %d, the round in flight when the writes ended "+
				"and the next: %d is another round or a split",
			commits, windowRounds, len(commits),
		)
	}

	return nil
}
