package protocol

import (
	"errors"
	"sync"
	"time"
)

// What one session's lookups of principals may ask: lookupBurst that find nobody
// at once, and one more for each lookupEvery after.
//
// decision: a lookup that found somebody is no longer counted, as the server then
// keeps who it is. One that finds nobody may be a question to the installation's
// directory each time. 1,024 hold the most names one RPC lookup takes, 1,000, and
// eight access lists of the 128 entries a file's may have. A hundred a minute
// after is what RFC 18 §7.3 gives a client address's claims. A SID or a name the
// directory is never asked for counts too, since the service does not say which it
// asked. Overturned by a client refused in ordinary use, or by a service that says
// it, when only those it asked are to count.
const (
	lookupBurst = 1024
	lookupEvery = time.Minute / 100
)

// ErrTooManyLookups refuses a lookup past what its session may ask. It says
// nothing of the principal, so it is never answered as one nobody holds.
var ErrTooManyLookups = errors.New("smb: the session's lookups found nobody too often")

// Lookups bounds what one session's lookups ask, whatever they are for: every
// Session a re-authentication publishes carries the same one. Its zero value has
// asked nothing. It is safe for concurrent use, and holds no lock while a lookup
// runs.
type Lookups struct {
	mu      sync.Mutex
	running int
	// clear is when every lookup that found nobody so far will have worn off.
	// Each moves it lookupEvery on.
	clear time.Time
}

// Do runs find, one lookup of a principal, and answers its error, or refuses it
// with ErrTooManyLookups. It counts find while it runs, so those that run at once
// keep to the bound together, and no more once it found somebody. One that failed
// stays counted, since it may have asked.
func (l *Lookups) Do(find func() error) error {
	if !l.start(time.Now()) {
		return ErrTooManyLookups
	}
	err := errors.New("smb: the lookup did not return")
	defer func() { l.end(time.Now(), err == nil) }()
	err = find()
	return err
}

func (l *Lookups) start(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if max(l.clear.Sub(now), 0) > time.Duration(lookupBurst-1-l.running)*lookupEvery {
		return false
	}
	l.running++
	return true
}

func (l *Lookups) end(now time.Time, found bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running--
	if found {
		return
	}
	if l.clear.Before(now) {
		l.clear = now
	}
	l.clear = l.clear.Add(lookupEvery)
}
