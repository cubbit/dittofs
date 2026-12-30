package memory

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/remote"
)

// Rule selects the calls an injected effect fires on. A call matches when its
// operation, direction and name match, the effect can apply to it (a Flip only
// to a get covering its offset), and When,
// if set, returns true as the call enters. The rule fires on the matching
// calls numbered From to From+Count-1, counted from Inject, as pkg/sim's Rule
// counts them.
type Rule struct {
	Op    string           // "put", "get" or "health", RFC 4 §4.12's op values; "" matches every call
	Dir   remote.Direction // for "health" only: the probe's direction; zero matches both
	Name  remote.Name      // zero matches every name
	From  int              // the first matching call it fires on, counted from Inject; 0 means 1
	Count int              // how many calls from From; 0 means every one
	When  func(Match) bool // nil matches every call; else also required, checked as the call enters
}

// Match is the call a rule's When is asked about.
type Match struct {
	Op      string
	Dir     remote.Direction // a probe's direction; a put's DirPut, a get's DirGet
	Name    remote.Name
	Attempt int // 1 for the first call naming Name since Inject, 2 for the next
}

// Effect is what an injected rule does to the calls it fires on: one of the
// constructors of this package.
type Effect interface {
	// effect names the effect in Inject's panic.
	effect() string

	// applies says whether the effect can act on a call of op.
	applies(op string) bool
}

type (
	failEffect  struct{ err error }
	loseEffect  struct{}
	cutEffect   struct{ after int64 }
	shortEffect struct{ after int64 }
)

func (failEffect) effect() string      { return "Fail" }
func (failEffect) applies(string) bool { return true }

func (loseEffect) effect() string         { return "Lose" }
func (loseEffect) applies(op string) bool { return op == "put" }

func (cutEffect) effect() string         { return "Cut" }
func (cutEffect) applies(op string) bool { return op == "put" || op == "get" }

func (shortEffect) effect() string         { return "Short" }
func (shortEffect) applies(op string) bool { return op == "get" }

// Fail makes the call return err without reaching the store, so the store's
// record does not count it. err is returned as given. A nil err panics, since
// the wrapper never answers a call in the store's place with a success.
func Fail(err error) Effect {
	if err == nil {
		panic("memory: Fail of a nil error")
	}

	return failEffect{err}
}

// Lose makes a put that the store stores fail anyway, wrapping
// remote.ErrTransient: the block is stored and its reply lost. A put the store
// refuses returns the store's error.
func Lose() Effect { return loseEffect{} }

// Cut stops a put's or a get's body after `after` bytes, failing wrapping
// remote.ErrTransient in place of the rest and of its end, so a body of
// exactly `after` bytes is cut too. A cut put stores nothing, since the store
// stores only a body read whole. A body shorter than `after` bytes is not cut.
// A negative after panics.
func Cut(after int64) Effect {
	if after < 0 {
		panic(fmt.Sprintf("memory: Cut after %d bytes", after))
	}

	return cutEffect{after}
}

// Short ends a get's body after `after` bytes with io.EOF, as a stream that
// ends early, so the reader sees a block or range shorter than it asked for
// and no error from the store. A body shorter than `after` bytes ends as it
// is. A negative after panics.
func Short(after int64) Effect {
	if after < 0 {
		panic(fmt.Sprintf("memory: Short after %d bytes", after))
	}

	return shortEffect{after}
}

// injection is one injected rule and the calls it has counted.
type injection struct {
	rule     Rule
	eff      Effect
	calls    int                 // matching calls since Inject
	attempts map[remote.Name]int // matching-before-When calls since Inject, per name
}

// injected is the wrapper's injected rules, in injection order.
type injected struct {
	mu    sync.Mutex
	rules []*injection
}

// Inject adds rule r with effect e, from the next call on, and returns the
// func that removes it; removing it again does nothing. Rules on one call are
// counted in injection order, and their effects compose: a put or a get's
// first Fail injected ends it before the store is reached, over every other
// effect; a probe's Fails and Holds act in injection order, so a Hold injected
// before a Fail holds the probe and then fails it; Cuts and Shorts wrap the body in
// injection order, and Flips, Holds and Links act on the body as it is read;
// a Lose acts only on a put the store stored. Only put, get and health are
// matched: every other call passes through. A call to a closed store, a put
// or a put probe while the wrapper is read-only, a put with no body, a
// negative size or a checksum of the wrong length, and a get of a range of no
// bytes or one starting before the block are refused before any fault, as
// before any request, and no rule counts them. A rule counts every other call
// it matches, one an earlier effect or the store ends included, so a Count can
// be used up without taking effect. When runs under the wrapper's lock and
// must not call the wrapper; two calls entering together may both pass a When
// on the load before either reaches the store.
//
// decision: Inject panics, naming the effect and the operation, when r.Op
// names an operation e cannot apply to (Lose on a get, Cut on a probe, Hold at
// a byte past 0 on a probe), since
// that is a mistake in the test, not a fault the code under test should see;
// a rule with Op "" matches only the calls its effect applies to. It panics
// too on an Op outside the three, a Dir on a rule not of "health", and a
// negative From or Count, a Name on a rule of "health", whose probes name no
// block, and a nil e.
func (w *Wrapper) Inject(r Rule, e Effect) (remove func()) {
	if e == nil {
		panic("memory: Inject of a nil Effect")
	}

	switch {
	case r.Op != "" && r.Op != "put" && r.Op != "get" && r.Op != "health":
		panic(fmt.Sprintf("memory: Inject of %s on op %q, want put, get, health or empty", e.effect(), r.Op))
	case r.Op != "" && !e.applies(r.Op):
		panic(fmt.Sprintf("memory: Inject: %s cannot apply to a %s", e.effect(), r.Op))
	case r.Dir != 0 && r.Op != "health":
		panic(fmt.Sprintf("memory: Inject of %s: a direction on op %q, want health", e.effect(), r.Op))
	case r.Op == "health" && r.Name != remote.Name{}:
		panic(fmt.Sprintf("memory: Inject of %s: a name on a health rule", e.effect()))
	case r.From < 0 || r.Count < 0:
		panic(fmt.Sprintf("memory: Inject of %s: From %d, Count %d, want neither negative", e.effect(), r.From, r.Count))
	}

	in := &injection{rule: r, eff: e, attempts: make(map[remote.Name]int)}

	w.inj.mu.Lock()
	w.inj.rules = append(w.inj.rules, in)
	w.inj.mu.Unlock()

	return func() {
		w.inj.mu.Lock()
		defer w.inj.mu.Unlock()

		w.inj.rules = slices.DeleteFunc(w.inj.rules, func(x *injection) bool { return x == in })
	}
}

// fire counts the call m against every rule and returns the effects of the
// rules that fire on it, in injection order. rng is the extent a get reads,
// which only a Flip's match reads; the zero Range for every other call.
func (w *Wrapper) fire(m Match, rng remote.Range) []Effect {
	w.inj.mu.Lock()
	defer w.inj.mu.Unlock()

	var out []Effect

	for _, in := range w.inj.rules {
		r := in.rule
		if (r.Op != "" && r.Op != m.Op) || !in.eff.applies(m.Op) ||
			(r.Dir != 0 && r.Dir != m.Dir) || (r.Name != remote.Name{} && r.Name != m.Name) {
			continue
		}

		if f, ok := in.eff.(flipEffect); ok && !f.covers(rng) {
			continue
		}

		in.attempts[m.Name]++
		m.Attempt = in.attempts[m.Name]

		if r.When != nil && !r.When(m) {
			continue
		}

		in.calls++

		from := max(r.From, 1)
		if in.calls >= from && (r.Count == 0 || in.calls < from+r.Count) {
			out = append(out, in.eff)
		}
	}

	return out
}

// failed returns the error of the first Fail in effs, or nil.
func failed(effs []Effect) error {
	for _, e := range effs {
		if f, ok := e.(failEffect); ok {
			return f.err
		}
	}

	return nil
}

func (w *Wrapper) put(ctx context.Context, name remote.Name, body io.Reader, size int64, sum []byte) error {
	// A put the store refuses before reading its body is refused before any
	// fault, as before any byte is sent.
	if w.s.refusePut(body, size, sum) != nil {
		return w.s.Put(ctx, name, body, size, sum)
	}

	effs := w.fire(Match{Op: "put", Dir: remote.DirPut, Name: name}, remote.Range{})
	if err := failed(effs); err != nil {
		return err
	}

	lose := false

	for _, e := range effs {
		switch e := e.(type) {
		case cutEffect:
			body = &cutReader{r: body, left: e.after}
		case loseEffect:
			lose = true
		}
	}

	if t := newTimed(ctx, body, effs, true, 0); t != nil {
		body = t
	}

	err := w.s.Put(ctx, name, body, size, sum)
	if err == nil && lose {
		return fmt.Errorf("memory: put of block %x stored, its reply lost: %w", name, remote.ErrTransient)
	}

	return err
}

func (w *Wrapper) get(ctx context.Context, name remote.Name, r remote.Range) (io.ReadCloser, remote.StoredSum, error) {
	// A closed store, and a range of no bytes, refuse before any fault, as
	// before any request, and record the call.
	if w.s.closed.Load() || emptyRange(r) {
		return w.s.Get(ctx, name, r)
	}

	// A whole-block get reads the block's extent as it enters, so a Flip
	// past a block's end does not match it.
	ext := r
	if ext == (remote.Range{}) {
		w.s.ns.mu.Lock()
		ext.Len = int64(len(w.s.ns.objects[blockKey(name)].body))
		w.s.ns.mu.Unlock()
	}

	effs := w.fire(Match{Op: "get", Dir: remote.DirGet, Name: name}, ext)
	if err := failed(effs); err != nil {
		return nil, remote.StoredSum{}, err
	}

	body, stored, err := w.s.Get(ctx, name, r)
	if err != nil {
		return nil, stored, err
	}

	for _, e := range effs {
		switch e := e.(type) {
		case cutEffect:
			body = cutReadCloser{&cutReader{r: body, left: e.after}, body}
		case shortEffect:
			body = struct {
				io.Reader
				io.Closer
			}{io.LimitReader(body, e.after), body}
		}
	}

	if t := newTimed(ctx, body, effs, false, r.Off); t != nil {
		body = timedReadCloser{t, body}
	}

	return body, stored, nil
}

func (w *Wrapper) health(ctx context.Context, d remote.Direction) error {
	if w.s.closed.Load() {
		return w.s.Health(ctx, d)
	}

	// decision: a probe has no body, so its Holds act before the store's
	// call, in injection order with its Fails, and the store's record does not
	// count a held probe in flight, since nothing reads probes in flight. Hold
	// it inside the store's call if a check needs hung probes in that record.
	for _, e := range w.fire(Match{Op: "health", Dir: d}, remote.Range{}) {
		switch e := e.(type) {
		case failEffect:
			return e.err
		case holdEffect:
			if err := wait(ctx, e.release, nil); err != nil {
				return err
			}
		}
	}

	return w.s.Health(ctx, d)
}

// cutReader yields left bytes of r, then fails wrapping remote.ErrTransient in
// place of the next read, or of the end r reports with its last bytes. A body
// that ends first ends as r does.
type cutReader struct {
	r    io.Reader
	left int64
}

func (c *cutReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, fmt.Errorf("memory: body cut: %w", remote.ErrTransient)
	}

	if int64(len(p)) > c.left {
		p = p[:c.left]
	}

	n, err := c.r.Read(p)
	c.left -= int64(n)

	if err == io.EOF && c.left == 0 {
		return n, fmt.Errorf("memory: body cut: %w", remote.ErrTransient)
	}

	return n, err
}

// cutReadCloser is a cut get's body, whose Close closes the store's reader.
type cutReadCloser struct {
	*cutReader
	io.Closer
}
