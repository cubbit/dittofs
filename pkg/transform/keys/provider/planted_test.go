package provider

import (
	"bytes"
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
)

// secretsOf is every secret p knows that must never be written: each master
// key of its key files and their passphrase, every key its cache holds that a
// record keeps wrapped, and the keys key derived from each export key among
// them. A key a record holds in the clear, a non-encrypting namespace's
// chunk-ID key, is no secret: its keys object carries it.
func secretsOf(p *Provider) map[string][]byte {
	out := make(map[string][]byte)
	if cfg := p.cfg.Load(); cfg != nil && cfg.KeyFile != "" {
		out["the passphrase"] = []byte(cfg.Passphrase)
		for _, path := range append([]string{cfg.KeyFile}, cfg.RetiredKeyFiles...) {
			// A file a test removed, or one under another passphrase, gives
			// nothing to search for.
			raw, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if _, key, err := keyfile.Open(raw, cfg.Passphrase); err == nil {
				out["the master key of "+path] = key
			}
		}
	}

	p.cache.mu.RLock()
	defer p.cache.mu.RUnlock()
	for ns, set := range p.cache.sets {
		for s, e := range set {
			rec, err := decodeKeyRecord(e.row.Record)
			if e.key == nil || err != nil || len(rec.masterKeyID) == 0 || !drawn(e.key) {
				continue
			}
			name := fmt.Sprintf("%s %x of namespace %s", s.kind, s.id, ns)
			out[name] = bytes.Clone(e.key)
			if s.kind == kindExportKey {
				if kk, err := keysKey(e.key, ns); err == nil {
					out["the keys key of "+name] = kk
				}
			}
		}
	}
	return out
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

// leakWatch searches, when its test ends, everything the providers it
// watches wrote or reported: its log, text and JSON at debug level, every
// error given to it, each provider's Status and every keys object put to its
// buckets, for the secrets the providers knew and any planted beside them.
// Each provider's secrets are taken when it is watched, at each error and at
// the end, so a key a rotation or a destroy dropped from the cache meanwhile
// is still searched for if it was cached at one of those.
type leakWatch struct {
	text, json lockedBuffer
	log        *slog.Logger

	mu        sync.Mutex
	secrets   map[string][]byte
	providers []*Provider
	buckets   []*buckets
	errs      []error
}

// newLeakWatch is a watch that searches when t ends.
func newLeakWatch(t testing.TB) *leakWatch {
	w := &leakWatch{secrets: make(map[string][]byte)}
	level := &slog.HandlerOptions{Level: slog.LevelDebug}
	w.log = slog.New(slog.NewMultiHandler(slog.NewTextHandler(&w.text, level), slog.NewJSONHandler(&w.json, level)))
	// The watch holds every log line and keys object of the test, so it is let
	// go once searched, before a heap check sees it.
	prof.Cleanup(t, func() { w.search(t) })
	return w
}

// watch adds p, whose Deps.Logger is w.log, and takes its secrets now.
func (w *leakWatch) watch(p *Provider) {
	w.mu.Lock()
	w.providers = append(w.providers, p)
	w.mu.Unlock()
	w.harvest()
}

// objects adds every keys object put to b.
func (w *leakWatch) objects(b *buckets) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buckets = append(w.buckets, b)
}

// err records err for the search and returns it.
func (w *leakWatch) err(err error) error {
	if err == nil {
		return nil
	}
	w.mu.Lock()
	w.errs = append(w.errs, err)
	w.mu.Unlock()
	w.harvest()
	return err
}

// harvest takes every watched provider's secrets now.
func (w *leakWatch) harvest() {
	w.mu.Lock()
	ps := slices.Clone(w.providers)
	w.mu.Unlock()
	for _, p := range ps {
		s := secretsOf(p)
		w.mu.Lock()
		maps.Copy(w.secrets, s)
		w.mu.Unlock()
	}
}

func (w *leakWatch) search(t testing.TB) {
	t.Helper()
	w.harvest()
	w.mu.Lock()
	defer w.mu.Unlock()
	places := map[string]string{"the log": w.text.String(), "the JSON log": w.json.String()}
	for i, p := range w.providers {
		st := p.Status()
		places[fmt.Sprintf("provider %d's Status", i)] = fmt.Sprintf("%+v %#v", st, st)
	}
	for i, err := range w.errs {
		places[fmt.Sprintf("error %d", i)] = errText(err)
	}
	for _, b := range w.buckets {
		b.mu.Lock()
		for ns, s := range b.stores {
			s.mu.Lock()
			for i, body := range s.bodies {
				places[fmt.Sprintf("keys object %d put for namespace %s", i, ns)] = string(body)
			}
			s.mu.Unlock()
		}
		b.mu.Unlock()
	}
	searchSecrets(t, w.secrets, places)
}
