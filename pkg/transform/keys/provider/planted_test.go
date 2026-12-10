package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// harvested is what secretsOf found: the secrets no place may hold, the
// clear chunk-ID keys of non-encrypting namespaces, which only a keys object
// may hold, and how many records wrapped under a master key p holds it met
// and opened.
type harvested struct {
	secrets, clear  map[string][]byte
	wrapped, opened int
}

// secretsOf is every secret p knows: its key files' master keys and their
// passphrase, its key service's client key, and the key of every record its
// configuration's namespaces hold, each wrapped one opened through p's
// custody, with the keys key derived from each export key; and every key its
// cache holds. A key a record holds in the clear is a secret unless it is a
// chunk-ID key of a namespace holding no data or chunking key: the one key
// RFC 5 lets a keys object carry in the clear. A record whose master key p
// does not hold, or that is destroyed, gives nothing.
func secretsOf(ctx context.Context, p *Provider) harvested {
	h := harvested{secrets: make(map[string][]byte), clear: make(map[string][]byte)}
	add := func(name string, key []byte) {
		if drawn(key) {
			h.secrets[name] = bytes.Clone(key)
		}
	}
	if cfg := p.cfg.Load(); cfg != nil {
		if cfg.KeyFile != "" {
			add("the passphrase", []byte(cfg.Passphrase))
			for _, path := range append([]string{cfg.KeyFile}, cfg.RetiredKeyFiles...) {
				// A file a test removed, or one under another passphrase,
				// gives nothing to search for.
				raw, err := os.ReadFile(path)
				if err != nil {
					continue
				}
				if _, key, err := keyfile.Open(raw, cfg.Passphrase); err == nil {
					add("the master key of "+path, key)
				}
			}
		}
		if k := cfg.KMIP.ClientKey; len(k) > 0 {
			add("the key service's client key PEM", k)
			if block, _ := pem.Decode(k); block != nil {
				add("the key service's client key DER", block.Bytes)
			}
		}
	}

	nss := make(map[entity.NamespaceID]struct{})
	if listed, err := p.records.Namespaces(ctx, p.store); err == nil {
		for _, ns := range listed {
			nss[ns] = struct{}{}
		}
	}
	p.cache.mu.RLock()
	for ns, set := range p.cache.sets {
		nss[ns] = struct{}{}
		for s, e := range set {
			// A clear record's key comes from the records, below, by its kind.
			if rec, err := decodeKeyRecord(e.row.Record); e.key != nil && err == nil && len(rec.masterKeyID) > 0 {
				add(fmt.Sprintf("the cached %s %x of namespace %s", s.kind, s.id, ns), e.key)
			}
		}
	}
	p.cache.mu.RUnlock()

	for ns := range nss {
		rows, err := p.records.Load(ctx, ns)
		if err != nil {
			continue
		}
		encrypts := slices.ContainsFunc(rows, func(r Row) bool { return encryptingKind(r.Kind) })
		for _, row := range rows {
			rec, err := decodeKeyRecord(row.Record)
			if err != nil || len(rec.key) == 0 {
				continue
			}
			name := fmt.Sprintf("%s %x of namespace %s", row.Kind, row.ID, ns)
			if len(rec.masterKeyID) == 0 {
				if row.Kind == keys.KindChunkIDKey && !encrypts {
					h.clear[name] = bytes.Clone(rec.key)
				} else {
					add(name+", held in the clear", rec.key)
				}
				continue
			}
			if !p.custody.owns(rec.masterKeyID) {
				continue
			}
			h.wrapped++
			key, err := p.unwrap(ctx, rec.key, wrapAAD(ns[:], row.Kind, row.ID))
			if err != nil {
				continue
			}
			h.opened++
			add(name, key)
			if row.Kind == kindExportKey {
				if kk, err := keysKey(key, ns); err == nil {
					add("the keys key of "+name, kk)
				}
			}
		}
	}
	return h
}

// drawn reports whether key holds more than one byte value: a key a test
// built by repeating one byte is not searched for, since its encodings are
// runs any text can hold.
func drawn(key []byte) bool {
	return len(key) > 0 && bytes.Count(key, key[:1]) != len(key)
}

// searchSecrets fails t for every place whose text holds a secret, raw or in
// any encoding encodings lists.
func searchSecrets(t testing.TB, secrets map[string][]byte, places map[string]string) {
	t.Helper()
	for _, secret := range slices.Sorted(maps.Keys(secrets)) {
		for form, needle := range encodings(t, secrets[secret]) {
			for place, text := range places {
				if strings.Contains(text, needle) {
					t.Errorf("%s holds %s, %s", place, secret, form)
				}
			}
		}
	}
}

// errText is every way an error is printed.
func errText(err error) string { return fmt.Sprintf("%v %+v %#v", err, err, err) }

// lockedBuffer is a log sink safe for the concurrent writes of a provider's
// check, repair passes and readers.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// reset empties l and drops its memory, which Buffer.Reset would keep; a
// provider that still logs writes to the empty buffer.
func (l *lockedBuffer) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.b = bytes.Buffer{}
}

// leakWatch searches, when its test ends, everything the providers it
// watches wrote or reported: its log, text and JSON at debug level, every
// error and Status given to it, each provider's last Status and every keys
// object put to its buckets, for the secrets the providers knew. Secrets are
// taken when a provider is watched, at each harvest and at the end, so a key
// a destroy drops is searched for when a harvest came before the destroy.
type leakWatch struct {
	text, json lockedBuffer
	log        *slog.Logger
	buckets    *buckets // nil when no keys object is searched
	// skip, when set, says why the search does not run.
	skip string

	mu        sync.Mutex
	h         harvested
	providers []*Provider
	errs      []error
	statuses  []string
}

// newLeakWatch is a watch over b's keys objects that searches when t ends.
func newLeakWatch(t testing.TB, b *buckets) *leakWatch {
	w := &leakWatch{buckets: b, h: harvested{secrets: make(map[string][]byte), clear: make(map[string][]byte)}}
	level := &slog.HandlerOptions{Level: slog.LevelDebug}
	w.log = slog.New(slog.NewMultiHandler(slog.NewTextHandler(&w.text, level), slog.NewJSONHandler(&w.json, level)))
	// The watch holds every log line and error of the test, and a stop the
	// test registered still points at it at the heap check, so the search
	// releases what it held, before a heap check sees it. It leaves the
	// buckets: the rig holds them anyway, and a body is added by a put, not by
	// a Get.
	prof.Cleanup(t, func() { w.search(t) })
	return w
}

// logger is the watch's log, teed to l when l is set, for a test that reads
// its own.
func (w *leakWatch) logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return w.log
	}
	return slog.New(slog.NewMultiHandler(l.Handler(), w.log.Handler()))
}

// watch adds p, logging to the watch, and harvests.
func (w *leakWatch) watch(p *Provider) {
	w.mu.Lock()
	w.providers = append(w.providers, p)
	w.mu.Unlock()
	w.harvest()
}

// err records err for the search and returns it.
func (w *leakWatch) err(err error) error {
	if err != nil {
		w.mu.Lock()
		w.errs = append(w.errs, err)
		w.mu.Unlock()
	}
	return err
}

// id is err recording RotateDataKey's error.
func (w *leakWatch) id(id keys.MaterialID, err error) (keys.MaterialID, error) {
	return id, w.err(err)
}

// key is err recording Get's error.
func (w *leakWatch) key(key []byte, err error) ([]byte, error) {
	return key, w.err(err)
}

// status is p's Status, recorded for the search.
func (w *leakWatch) status(p *Provider) Status {
	st := p.Status()
	w.mu.Lock()
	w.statuses = append(w.statuses, fmt.Sprintf("%+v %#v", st, st))
	w.mu.Unlock()
	return st
}

// harvest takes every watched provider's secrets now.
func (w *leakWatch) harvest() {
	w.mu.Lock()
	ps := slices.Clone(w.providers)
	w.mu.Unlock()
	for _, p := range ps {
		h := secretsOf(context.Background(), p)
		w.mu.Lock()
		maps.Copy(w.h.secrets, h.secrets)
		maps.Copy(w.h.clear, h.clear)
		w.h.wrapped += h.wrapped
		w.h.opened += h.opened
		w.mu.Unlock()
	}
}

func (w *leakWatch) search(t testing.TB) {
	t.Helper()

	defer w.release()
	if w.skip != "" {
		return
	}
	w.harvest()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.providers) > 0 && w.h.wrapped > 0 && w.h.opened == 0 {
		t.Errorf("leak watch opened none of the %d wrapped records it met, so it searched for no key", w.h.wrapped)
	}
	places := map[string]string{"the log": w.text.String(), "the JSON log": w.json.String()}
	for i, p := range w.providers {
		st := p.Status()
		places[fmt.Sprintf("provider %d's last Status", i)] = fmt.Sprintf("%+v %#v", st, st)
	}
	for i, st := range w.statuses {
		places[fmt.Sprintf("Status %d", i)] = st
	}
	for i, err := range w.errs {
		places[fmt.Sprintf("error %d", i)] = errText(err)
	}
	searchSecrets(t, w.h.clear, places)
	if w.buckets != nil {
		w.buckets.mu.Lock()
		for ns, s := range w.buckets.stores {
			s.mu.Lock()
			for i, body := range s.bodies {
				places[fmt.Sprintf("keys object %d put for namespace %s", i, ns)] = string(body)
			}
			s.mu.Unlock()
		}
		w.buckets.mu.Unlock()
	}
	searchSecrets(t, w.h.secrets, places)
}

// release lets go of the errors, Statuses and logs the watch kept for its
// search, which it does also when the search does not run.
func (w *leakWatch) release() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.errs, w.statuses = nil, nil
	w.text.reset()
	w.json.reset()
}

// failures is a testing.TB that keeps what Errorf reports.
type failures struct {
	testing.TB
	got []string
}

func (f *failures) Errorf(format string, args ...any) {
	f.got = append(f.got, fmt.Sprintf(format, args...))
}
func (f *failures) Helper() {}

// A watch that has searched holds nothing of what it searched: not the errors
// and Statuses given to it, nor its two logs. A watch that keeps them leaves
// them live for whatever still points at the watch, such as a stop a test
// registered, up to a heap check at the end of the test. A random key planted
// in an error and in the log is found by the search, which therefore comes
// before the release.
func TestTheLeakWatchLetsGoOnceSearched(t *testing.T) {
	w := newLeakWatch(t, nil)
	w.skip = "searched by hand below"

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("a random key: %v", err)
	}

	w.h.secrets["a planted key"] = key
	pad := strings.Repeat("x", 1<<16)
	_ = w.err(fmt.Errorf("an error with %x", key))
	w.mu.Lock()
	w.statuses = append(w.statuses, "a Status")
	w.mu.Unlock()
	w.log.Debug("a line", "key", fmt.Sprintf("%x", key), "padding", pad)

	if w.text.String() == "" || w.json.String() == "" {
		t.Fatalf(
			"the watch's logs are empty before the search: text %q, JSON %q",
			w.text.String(),
			w.json.String(),
		)
	}

	w.skip = ""
	ft := &failures{TB: t}
	w.search(ft)

	for _, place := range []string{"error 0", "the log"} {
		want := place + " holds a planted key, hex"
		if !slices.Contains(ft.got, want) {
			t.Errorf("the search reported %q, want %q among them", ft.got, want)
		}
	}

	w.mu.Lock()
	errs, statuses := len(w.errs), len(w.statuses)
	w.mu.Unlock()

	if errs != 0 || statuses != 0 {
		t.Errorf(
			"after the search the watch holds %d errors and %d Statuses, want 0 and 0",
			errs,
			statuses,
		)
	}

	if got := w.text.String(); got != "" {
		t.Errorf("after the search the watch's text log holds %d bytes, want 0", len(got))
	}

	if got := w.json.String(); got != "" {
		t.Errorf("after the search the watch's JSON log holds %d bytes, want 0", len(got))
	}

	for name, b := range map[string]*lockedBuffer{"text": &w.text, "JSON": &w.json} {
		b.mu.Lock()
		kept := b.b.Cap()
		b.mu.Unlock()

		if kept != 0 {
			t.Errorf(
				"after the search the watch's %s log keeps %d bytes of memory, want 0",
				name,
				kept,
			)
		}
	}
}

// A search that does not run, a watch whose test searches by hand, lets go
// all the same.
func TestTheLeakWatchLetsGoWhenItSkips(t *testing.T) {
	w := newLeakWatch(t, nil)
	w.skip = "searched by hand"
	_ = w.err(errors.New("an error"))
	w.log.Debug("a line")
	w.search(t)
	w.mu.Lock()
	errs := len(w.errs)
	w.mu.Unlock()

	if errs != 0 || w.text.String() != "" {
		t.Errorf(
			"after a skipped search the watch holds %d errors and %d bytes of log, want none",
			errs,
			len(w.text.String()),
		)
	}
}

// The errors a test gives its watch are not live at the heap check, though a
// running provider's stop, registered with the test, still points at the
// watch: 32 errors of 1 MiB each, far over the heap slack, pass the check.
// A watch that keeps its errors past its search fails it.
func TestTheHeapCheckDoesNotSeeTheWatch(t *testing.T) {
	prof.Watch(t, prof.Options{})

	a := newMasterKey(t)
	r := newCheckRig(t, keystest.NewRecords())
	p, _ := r.open(t, configOf(a, nil, a.pass), nil)
	r.run(t, p)

	for i := range 32 {
		_ = r.leaks.err(fmt.Errorf("error %d %s", i, strings.Repeat("x", 1<<20)))
	}
}

// The watch finds a cached data key written to its log, and names it; with
// nothing written it finds nothing. A search that cannot fail passes here.
func TestTheLeakWatchFindsAKeyInItsLog(t *testing.T) {
	for _, leak := range []bool{false, true} {
		f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
		f.leaks.skip = "searched by hand below"
		ns := entity.NewNamespaceID()
		if err := f.p.CreateKeys(context.Background(), ns, true); err != nil {
			t.Fatalf("CreateKeys: %v", err)
		}
		id := idOf(t, f.records, ns, keys.KindDataKey)
		key, err := f.p.Get(context.Background(), keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: id})
		if err != nil {
			t.Fatalf("Get of the data key: %v", err)
		}
		if leak {
			f.leaks.log.Debug("leaking", "key", fmt.Sprintf("%x", key))
		}
		h := secretsOf(context.Background(), f.p)
		ft := &failures{TB: t}
		searchSecrets(ft, h.secrets, map[string]string{"the log": f.leaks.text.String()})
		want := fmt.Sprintf("the log holds %s %x of namespace %s, hex", keys.KindDataKey, id, ns)
		if found := slices.Contains(ft.got, want); found != leak || !leak && len(ft.got) != 0 {
			t.Errorf("leaked %v: the search reported %q; want %q among them: %v", leak, ft.got, want, leak)
		}
	}
}
