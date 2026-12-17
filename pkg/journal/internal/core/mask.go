package core

import "context"

// TimeMask names the times a call leaves alone, as the open it came through
// suspended them.
type TimeMask uint8

const (
	// TimeModify is the modification time.
	TimeModify TimeMask = 1 << iota
	// TimeAccess is the access time.
	TimeAccess
)

// Known reports whether m names only times defined here.
func (m TimeMask) Known() bool {
	return m&^(TimeModify|TimeAccess) == 0
}

// suspendedKey is the context key of the times a call leaves alone.
type suspendedKey struct{}

// WithSuspended returns ctx carrying m restricted to the times defined here,
// the times a removal or clone call leaves alone. Bits outside those times
// are ignored.
func WithSuspended(ctx context.Context, m TimeMask) context.Context {
	return context.WithValue(ctx, suspendedKey{}, m&(TimeModify|TimeAccess))
}

// Suspended is the times ctx carries for its call to leave alone, none when
// it carries none.
func Suspended(ctx context.Context) TimeMask {
	m, _ := ctx.Value(suspendedKey{}).(TimeMask)
	return m
}
