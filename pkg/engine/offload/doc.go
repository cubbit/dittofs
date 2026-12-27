// Package offload is the engine's offload pipeline: the states one pass takes
// its files through, from Capture to Mark (RFC 8 §6.3). It declares, in the
// components' contract types, exactly the calls it makes on each component,
// and the engine's own declarations embed those ports, as its Handle embeds
// Offers, so the engine's values satisfy both.
//
// It imports the standard library, the metadata entities, the components'
// contracts and the work scheduler, never os and never an implementation:
// what it makes durable it makes through its ports, and its state is rebuilt
// by offering again.
//
// decision: the journal's package is imported though it is an
// implementation, as the engine imports it, because the journal has no
// contract package; move the ports onto that contract once it is split out.
package offload
