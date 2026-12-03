package vfs

import (
	"context"
	"time"
)

// holdKey keys the hold a call carries. A struct type, never a string, so no
// other package's key can collide with it.
type holdKey struct{}

// WithHold bounds the service's one wait inside a call: behind a running clone
// or copy chunk. Zero, or no WithHold at all, answers ErrDelay(DelayClone) at
// once. A later WithHold on the same context replaces an earlier one, so the
// innermost bound is the one the call carries.
func WithHold(ctx context.Context, max time.Duration) context.Context {
	return context.WithValue(ctx, holdKey{}, max)
}

// Hold returns the bound WithHold set on ctx and whether the call carries one.
// It is false on a bare context, and a bound of zero is carried like any other.
func Hold(ctx context.Context) (max time.Duration, ok bool) {
	max, ok = ctx.Value(holdKey{}).(time.Duration)
	return max, ok
}

// waitGateKey keys the wait gate a call carries, as holdKey keys its hold.
type waitGateKey struct{}

// WithWaitGate lets the caller admit a call's waiting behind a running clone
// or copy chunk as it begins: the service calls admit once, before the call's
// first wait; ok false answers ErrDelay(DelayClone) at once, and release is
// called once, when the call returns after its last wait. A call that never
// waits never calls admit, and one with no gate waits within its hold alone.
func WithWaitGate(ctx context.Context, admit func() (release func(), ok bool)) context.Context {
	return context.WithValue(ctx, waitGateKey{}, admit)
}

// WaitGate returns the gate WithWaitGate set, and false when the call has none.
func WaitGate(ctx context.Context) (admit func() (release func(), ok bool), ok bool) {
	admit, ok = ctx.Value(waitGateKey{}).(func() (func(), bool))
	return admit, ok && admit != nil
}
