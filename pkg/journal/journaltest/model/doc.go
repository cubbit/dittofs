// Package model is a reference model of the journal as its caller sees it: per
// file, which bytes are held and which are absent, the content version and
// offloaded bit of each held byte, and the removal markers with their versions
// and settled state.
//
// The model keeps, per file, the records the caller's operations imply, and
// derives every answer by deciding each byte among them by precedence: the
// higher content version wins, and between equal versions the later record.
// That is the journal's own rule for rebuilding a file, so a crash is modelled
// by dropping the records it may have lost and deciding again.
//
// The model is driven with what the journal returned. Each operation takes the
// journal's result, checks that the RFC allows it, and applies it. Where the
// RFC leaves a choice to the journal, such as which stale fills a floor bucket
// refuses, how much of the dirty content one offer carries, or which unsynced
// records survive a crash, the model accepts any allowed outcome and continues
// from the one the journal took. After a crash, Compare finds the allowed state
// the journal shows and continues from it.
//
// The model is the expected answer only. It never stands in for storage.
//
// # Driving it
//
// Call the journal, then the model's operation of the same name with the
// journal's result: what the call returned, its error included, as the last
// arguments. For example, after v, err := h.WriteAt(id, off, p, mtime), call
// m.WriteAt(tag, id, off, p, mtime, v, err). Apply calls to the model in the
// order the journal's calls returned.
//
// An offload is three steps. Inside the Offload callback, first call Offer
// with the offer the journal gave; then call Report with each report and its
// error. After Offload returns, call EndOffer with what the callback returned
// and what Offload returned, whether or not the callback was called.
//
// A crash is Crash, the storage crash, then Reopen with the highest floor the
// journal was given, then Compare for every share before any other call on a
// file the crash left unknown; Unresolved lists them. Outside a crash, Compare
// may be called after any step, and the model-based test calls it after
// every one.
//
// The model takes no context: it does no I/O and never waits. A journal call
// refused with its context's error changed nothing, and is applied as such;
// Compare takes the context its reads of the journal run under.
//
// An error wraps ErrDiverged when the journal did what the RFC does not allow,
// and ErrMisuse when the model was called in a way it cannot take, which is
// the caller's bug, never the journal's.
//
// # The model-based test
//
// Check drives a Target, a journal with two shares, through a sequence of
// Steps, comparing it with the model after every one, and shrinks a
// divergence to a short sequence written as a corpus file. Generate draws a
// sequence from a seed, and ReadCorpus reads the sequences kept, which are
// replayed before any seed.
//
// # Crash coverage of Forget
//
// The model's Forget is not a crash oracle for the forget record itself. It
// applies an accepted forget as durable on return, so a crash after it keeps
// the tag dropped, but it does not model a crash during the forget, the
// forget record's durability or the liveness of its segment. The journal's
// conformance crash-and-reopen rows and its internal datapath tests cover
// those.
//
// decision: the model decides, against the real journal, writes, fills,
// truncates, deallocates, clone targets, deletes, settles, crashes, reopens,
// the forget of a share's tag and the one sync window a fail_window step
// arms, and Compare checks what Since yields. It
// also holds machinery for offers, their reports, releases and the offloaded
// marks, which only its own tests exercise against its played journal, since
// the real journal answers them with ErrNotImplemented. Repack changes no content, so it has no operation here. What it may
// drop shows only after a crash, where the model allows it: a settled
// removal's marker, and the hold a record backing nothing has on the change
// version. The model drives reservations, clone targets, draws and the
// version limit, sync marks and the four read-backs. It leaves out snapshot
// holds and stamps, and offers, their reports, releases and the offloaded
// marks (all stubs in the journal until the offload path lands), a clone
// target's refused specs, Strand, capacity limits other than the version
// limit and a reservation's own, loss records, a segment whose seal fails, and
// Stats. Each is checked by the conformance
// tests that own it. Add one here when the model-based test needs to drive
// it.
//
// decision: Strand has an effect but no step yet. A stranded tag's offers,
// releases and offloaded marks are refused with ErrStranded while its reads
// and writes answer as before, so a Strand step would turn the model's
// offload and release steps of the tag into refusals until the next Reopen
// drops the set, like the limit. The step is left to the next change of the
// model's alphabet; until it lands the conformance tests own the rule.
package model
