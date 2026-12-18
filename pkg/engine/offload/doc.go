// Package offload is the engine's offload pipeline: the states one pass takes
// its files through, from Capture to Mark (RFC 8 §6.3). It declares, in the
// components' contract types, exactly the calls it makes on each component,
// and the engine's own declarations embed those ports, so one value of the
// engine's Deps satisfies both.
//
// It imports the standard library, the metadata entities, the components'
// contracts and the work scheduler, never os, and never an implementation but
// the journal's, until the journal's contract is split out of it, as the
// engine does: what it makes durable it makes through its ports, and its
// state is rebuilt by offering again.
package offload
