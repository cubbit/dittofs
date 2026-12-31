package protocol

import (
	"context"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Listing is the enumeration of an open directory, one for every copy of its
// open. The queries of one open take turns, so each entry is answered once.
//
// ponytail: the pattern, a name's length at most, is charged to no pool beyond
// what every open is (RFC 24 §4.6). Charge it if the heap of an open that lists
// is seen past that.
type Listing struct {
	turn chan struct{} // full while a query has the listing
	scan Scan
}

// Scan is how far an enumeration is (MS-SMB2 3.3.1.10's EnumerationLocation and
// EnumerationSearchPattern). Its zero value is one no query was answered for.
type Scan struct {
	Pattern string // never empty once a query was answered
	// After is the entry answered last: 0 for none, ListedDot, ListedDotDot, or
	// the entry's own cursor.
	After vfs.Cursor
	Done  bool // nothing is left to answer
}

// The places of . and .. in an enumeration, before every entry's: RFC 7 §3.4
// keeps them from the digests a cursor is.
const (
	ListedDot    vfs.Cursor = 1
	ListedDotDot vfs.Cursor = 2
)

func newListing() *Listing { return &Listing{turn: make(chan struct{}, 1)} }

// Begin takes the listing's turn, waiting as long as ctx lasts, and answers how
// far it is. End gives the turn back.
func (l *Listing) Begin(ctx context.Context) (Scan, error) {
	select {
	case l.turn <- struct{}{}:
		return l.scan, nil
	case <-ctx.Done():
		return Scan{}, ctx.Err()
	}
}

// End gives back the turn Begin took, with the listing as far as scan is.
func (l *Listing) End(scan Scan) {
	l.scan = scan
	<-l.turn
}
