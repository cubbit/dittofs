package core

// Event is something only a protocol's own code sees happen. The protocol
// reports it and core counts it, under the series eventSeries gives it (§10.1).
type Event uint8

const (
	// CallbackSlotExpired is a back channel slot retired because its call
	// reached its deadline.
	CallbackSlotExpired Event = iota
	// CallbackSlotRefused is a back channel slot retired because the client
	// refused the slot's use.
	CallbackSlotRefused
	// CallbackStatusUnhandled is a back channel reply whose status no case
	// handles.
	CallbackStatusUnhandled
	events
)

// eventSeries is each event's vector and label values, in Event's order.
var eventSeries = [events]struct {
	vec    vec
	labels []string
}{
	CallbackSlotExpired:     {vCBSlotsRetired, []string{"deadline"}},
	CallbackSlotRefused:     {vCBSlotsRetired, []string{"refused"}},
	CallbackStatusUnhandled: {vCBUnhandled, nil},
}

// newCount resolves every event's series of fam and returns what counts one.
func newCount(fam [vecs]family) func(Event) {
	var series [events]adder
	for e, s := range eventSeries {
		series[e] = fam[s.vec](s.labels...)
	}
	return func(e Event) { series[e].Add(1) }
}
