package engine_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// A journal read the journal answers with ErrUnreadable, with no device error
// beside it, such as the gate of a file holding an unread record, is ErrIO
// (RFC 8 §12.1), never retry-later.
func TestJournalReadErrMapsUnreadableToErrIO(t *testing.T) {
	u := newUnit(t)

	err := u.e.JournalReadErr(fmt.Errorf("journal: %w: file holds an unread record", journal.ErrUnreadable))
	if !errors.Is(err, vfserr.ErrIO) {
		t.Errorf("journalReadErr(ErrUnreadable) = %v, want it to match ErrIO", err)
	}

	if errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("journalReadErr(ErrUnreadable) = %v, want it not to match ErrUnavailable", err)
	}
}
