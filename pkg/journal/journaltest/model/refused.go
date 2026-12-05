package model

import "slices"

// WriteRefused applies a refused attempt of a write through share tag: an
// attempt the journal drew version v for and then refused for want of a spare
// segment, after its first piece or pieces were already in a segment. The
// caller retried the write, so the call's own answer never shows the attempt.
//
// The attempt changes nothing a read or a count shows, in this process: the
// pieces never entered the index. What they did on the disk is the crash's
// question: a reopen's scan names them at v, whole or as a prefix of the
// write, and the retry's later version outranks them wherever it survives
// too. The record is held apart until a crash, where the crash states take it
// or not, decided like any unsynced write from what the journal shows. An
// attempt refused before its first piece appended leaves no record, which the
// state that takes none of it allows.
//
// decision: the pieces a refused unreserved write appended are kept as
// uncertain at a crash, as the journal's write path leaves them: appended,
// counted as the share's, unnamed by the index, and named by a reopen's scan.
// A reserved write publishes each piece as it lands, and its refusal is
// modeled as the reserved write it is (see Reservation). The record carries
// the whole payload, and the search accepts any prefix of it; no version
// above the first one issued after the crash is allowed, as for any record a
// crash leaves uncertain. Its ceiling: refused fill, truncate and deallocate
// attempts are not modeled, so a crash state that keeps one of their pieces
// shows as a false divergence of the sweep, never as a bug the model hides.
// Withdraw it if the journal ever drops an unnamed piece before a restart can
// scan it, or reports the extent a refused write held.
func (m *Model) WriteRefused(tag shareTag, id fileID, off int64, p []byte, mtime int64, v version) {
	if len(p) == 0 {
		return
	}
	f := m.claim(m.files[id], tag, id)
	m.seq++
	f.torn = append(f.torn, &record{
		kind: kindWrite, ext: extent{Off: off, Len: int64(len(p))},
		ver: v, seq: m.seq, data: slices.Clone(p), mtime: mtime,
	})
}
