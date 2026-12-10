package enginetest

import "slices"

// component is one part of the offload path an option asks the fixture to
// compose beside the engine. Its order is the order New checks them in.
type component int

const (
	carver component = iota
	chain
	syncer
	refs
)

// String is the component's name as a refusal names it.
func (c component) String() string {
	return [...]string{"carver", "chain", "syncer", "Refs"}[c]
}

// built is every component the fixture can compose; none yet.
var built []component

// WithCarver composes the carver and the assembler, as the node's content
// wiring builds them.
func WithCarver() Option { return asking(carver) }

// WithChain composes the transform chain over an in-memory key provider.
func WithChain() Option { return asking(chain) }

// WithSyncer composes the syncer over an in-memory remote store, through the
// codec's store, under the store's fault wrapper.
func WithSyncer() Option { return asking(syncer) }

// WithRefs composes the block reference records over the fixture's store.
func WithRefs() Option { return asking(refs) }

func asking(c component) Option {
	return func(f *Fixture) { f.asked = append(f.asked, c) }
}

// missing is the first component asked and not built, in the order carver,
// chain, syncer, Refs, whatever order they were asked in; false when every
// one asked is built.
func missing(asked, built []component) (component, bool) {
	for c := carver; c <= refs; c++ {
		if slices.Contains(asked, c) && !slices.Contains(built, c) {
			return c, true
		}
	}

	return 0, false
}

// refuseMissing fails the test at the first component its options asked for
// that the fixture cannot compose, before anything is opened.
func (f *Fixture) refuseMissing() {
	f.t.Helper()
	if c, ok := missing(f.asked, built); ok {
		f.t.Fatal(refuse("the " + c.String() + " is not composed"))
	}
}

// refuse is the text of the fixture's refusal of what it cannot do yet: an
// option's component, or a control over something not built.
//
// decision: a row that asks for a component or a control not built fails at
// this one check, so its known failure names one stable message, rather than
// being written only up to the part that exists. It stands in until the
// fixture composes every component and builds every control; withdraw it
// when the last refusal is replaced by its composition.
func refuse(what string) string {
	return "fixture: " + what
}
