// Package offload is the engine's offload pipeline: the states one pass takes
// its files through, from Capture to Mark (RFC 8 §6.3). It declares, in the
// components' contract types, exactly the calls it makes on each component,
// and the engine's own declarations embed those ports, as its Handle embeds
// Offers, so the engine's values satisfy both.
//
// It imports the standard library, the metadata entities, the components'
// contracts and the work scheduler, never os, and never an implementation but
// the journal's, until the journal's contract is split out of it, as the
// engine does: what it makes durable it makes through its ports, and its
// state is rebuilt by offering again.
package offload
