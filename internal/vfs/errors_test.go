package vfs

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The store contradicting itself is ErrInconsistent, not a store failure.
func TestAnInconsistentStoreIsErrInconsistent(t *testing.T) {
	for _, err := range []error{entity.ErrInconsistent, fmt.Errorf("%w: refcount below zero", metadata.ErrInconsistent)} {
		if got := storeErr(err); !errors.Is(got, vfs.ErrInconsistent) {
			t.Errorf("storeErr(%v): %v", err, got)
		}
	}
}

// The store's lock, grace, conflict and cross-share codes are the service's
// own errors, not a failed store.
func TestTheStoresRetryAndLockCodesAreTheirOwn(t *testing.T) {
	var delay *vfs.Delay
	var cross *vfs.CrossError
	for code, is := range map[merrs.ErrorCode]func(error) bool{
		merrs.ErrLocked:       func(e error) bool { return errors.Is(e, vfs.ErrLocked) },
		merrs.ErrLockConflict: func(e error) bool { return errors.Is(e, vfs.ErrLocked) },
		merrs.ErrGracePeriod:  func(e error) bool { return errors.Is(e, vfs.ErrGrace) },
		merrs.ErrConflict:     func(e error) bool { return errors.As(e, &delay) && delay.Cause == vfs.DelayConflict },
		merrs.ErrCrossShare:   func(e error) bool { return errors.As(e, &cross) && cross.Kind == vfs.CrossShare },
	} {
		if got := storeErr(&merrs.StoreError{Code: code, Message: "m"}); !is(got) || errors.Is(got, vfs.ErrUnavailable) {
			t.Errorf("storeErr of code %v: %v", code, got)
		}
	}
}

// A transaction still in conflict at its call's deadline committed nothing, so
// the call is one to run again.
func TestAConflictPastItsDeadlineIsADelay(t *testing.T) {
	conflict := fmt.Errorf("%w: %w", kv.ErrConflict, context.DeadlineExceeded)
	if got := storeErr(conflict); !errors.Is(got, &vfs.Delay{Cause: vfs.DelayConflict}) {
		t.Errorf("storeErr(%v): %v, want ErrDelay with the cause conflict", conflict, got)
	}
}

// A commit whose outcome is unknown may have changed the store, so it is
// ErrUnavailable whatever the store met beside it: neither a delay, which has the
// call run again, nor a refusal, which says that nothing changed.
func TestACommitInDoubtIsNoOtherAnswer(t *testing.T) {
	for _, beside := range []error{
		fmt.Errorf("%w: %w", kv.ErrConflict, context.DeadlineExceeded),
		entity.ErrDelay,
		entity.ErrStale,
		syscall.ENOSPC,
		&merrs.StoreError{Code: merrs.ErrConflict, Message: "m"},
		merrs.NewNotFoundError("doc", "entry"),
	} {
		if got := storeErr(fmt.Errorf("%w: %w", kv.ErrInDoubt, beside)); !errors.Is(got, vfs.ErrUnavailable) {
			t.Errorf("in doubt beside %v: %v, want ErrUnavailable", beside, got)
		}
	}
}

// The store's xattr refusals each reach the error RFC 17 §4.3 names: a value
// too large ErrInvalid with cause TooBig, a name too long ErrNameTooLong, a
// full file ErrNoSpace, a refused name ErrInvalid with cause BadName; any
// other invalid argument stays ErrInvalid with no cause.
func TestTheStoresXattrRefusalsAreToldApart(t *testing.T) {
	tooBig := &vfs.InvalidError{Cause: vfs.TooBig}
	badName := &vfs.InvalidError{Cause: vfs.BadName}
	for _, c := range []struct{ err, want error }{
		{entity.ErrXattrTooBig, tooBig},
		{entity.ErrNameTooLong, vfs.ErrNameTooLong},
		{&merrs.StoreError{Code: merrs.ErrNoSpace, Message: "m"}, vfs.ErrNoSpace},
		{entity.ErrInvalidName, badName},
		{merrs.NewInvalidArgumentError("m"), vfs.ErrInvalid},
	} {
		got := storeErr(c.err)
		var cause *vfs.InvalidError
		if !errors.Is(got, c.want) || errors.As(got, &cause) != (c.want == tooBig || c.want == badName) {
			t.Errorf("storeErr(%v): %v, want %v", c.err, got, c.want)
		}
	}
}

// The store's refusal of a delete for the read-only marker, which reaches
// the service only when the marker was set after the service read the file,
// keeps its cause: ErrAccess with the cause ReadOnly (RFC 7 §7.9).
func TestTheMarkersDeleteRefusalKeepsItsCause(t *testing.T) {
	err := &merrs.StoreError{Code: merrs.ErrAccessDenied, Message: "m", Cause: entity.ErrReadOnlyMarker}
	if got := storeErr(err); !errors.Is(got, &vfs.AccessError{Cause: vfs.AccessReadOnly}) {
		t.Errorf("storeErr(%v): %v, want ErrAccess with the cause ReadOnly", err, got)
	}
}
