package corpus

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// content is 64 KiB of seeded bytes, the same on every run.
func content() []byte {
	b := make([]byte, 64<<10)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(b)

	return b
}

func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// serve serves each file at its path on 127.0.0.1:0. The same path under
// /truncated announces the file's full length and sends half of it.
func serve(t *testing.T, files map[string][]byte) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, truncated := strings.CutPrefix(r.URL.Path, "/truncated")

		b, ok := files[path]
		if !ok {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Length", strconv.Itoa(len(b)))

		if truncated {
			b = b[:len(b)/2]
		}

		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)

	return srv
}

// corpusFixture is a server holding a plain file and a gzipped one, and the
// entries pinning them.
type corpusFixture struct {
	srv       *httptest.Server
	raw       []byte
	film, src Entry
}

func newFixture(t *testing.T) corpusFixture {
	t.Helper()

	raw := content()
	gz := gzipped(t, raw)
	srv := serve(t, map[string][]byte{
		"/film.mp4":   raw,
		"/src.tar.gz": gz,
	})

	return corpusFixture{
		srv: srv, raw: raw,
		film: Entry{Kind: "media", Name: "film.mp4", URL: srv.URL + "/film.mp4", Download: sha256.Sum256(raw), Stored: sha256.Sum256(raw)},
		src:  Entry{Kind: "source", Name: "src.tar", URL: srv.URL + "/src.tar.gz", Download: sha256.Sum256(gz), Stored: sha256.Sum256(raw)},
	}
}

func readStored(t *testing.T, dir string, e Entry) []byte {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(dir, e.Kind, e.Name))
	if err != nil {
		t.Fatalf("%s/%s: %v", e.Kind, e.Name, err)
	}

	return b
}

// Fetch stores each entry at <dir>/<kind>/<name>, a .gz decompressed; fetches
// a stored file changed by a byte again; and downloads nothing once every
// file is stored, which a closed server would refuse.
func TestFetchStoresEachEntry(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	entries := []Entry{f.film, f.src}

	if err := Fetch(t.Context(), http.DefaultClient, dir, entries); err != nil {
		t.Fatalf("first fetch: %v", err)
	}

	for _, e := range entries {
		if got := readStored(t, dir, e); !bytes.Equal(got, f.raw) {
			t.Errorf("%s/%s after the first fetch: %d bytes, want the %d served, decompressed", e.Kind, e.Name, len(got), len(f.raw))
		}
	}

	changed := append([]byte(nil), f.raw...)
	changed[len(changed)/2] ^= 1

	if err := os.WriteFile(filepath.Join(dir, f.src.Kind, f.src.Name), changed, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Fetch(t.Context(), http.DefaultClient, dir, entries); err != nil {
		t.Fatalf("fetch over a changed file: %v", err)
	}

	if got := readStored(t, dir, f.src); !bytes.Equal(got, f.raw) {
		t.Errorf("%s/%s changed by a byte was kept, want it fetched again", f.src.Kind, f.src.Name)
	}

	f.srv.Close()

	if err := Fetch(t.Context(), http.DefaultClient, dir, entries); err != nil {
		t.Errorf("fetch with every file stored: %v, want nothing downloaded", err)
	}
}

// An entry whose bytes do not match is refused and leaves no file under its
// name, nor a temporary one beside it, and the entry beside it is fetched.
func TestFetchRefuses(t *testing.T) {
	f := newFixture(t)

	for _, tc := range []struct {
		name  string
		entry func(Entry, Entry) Entry // from film and src
		old   bool                     // a changed file is stored under the name first
		want  string
	}{
		{"a download that does not match", func(film, _ Entry) Entry { film.Download[0] ^= 1; return film }, false, "downloaded SHA-256"},
		{"a stored file that does not match", func(_, src Entry) Entry { src.Stored[0] ^= 1; return src }, false, "stored SHA-256"},
		{"a changed file whose refetch does not match", func(film, _ Entry) Entry { film.Download[0] ^= 1; return film }, true, "downloaded SHA-256"},
		{"a truncated download", func(film, _ Entry) Entry { film.URL = f.srv.URL + "/truncated/film.mp4"; return film }, false, "unexpected EOF"},
		{"a truncated gzip download", func(_, src Entry) Entry { src.URL = f.srv.URL + "/truncated/src.tar.gz"; return src }, false, "unexpected EOF"},
		{"a missing file", func(film, _ Entry) Entry { film.URL = f.srv.URL + "/gone.mp4"; return film }, false, "404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bad := tc.entry(f.film, f.src)
			good := f.film
			good.Kind, good.Name = "vm", "image.raw"

			if tc.old {
				if err := os.MkdirAll(filepath.Join(dir, bad.Kind), 0o755); err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(filepath.Join(dir, bad.Kind, bad.Name), []byte("changed"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			err := Fetch(t.Context(), http.DefaultClient, dir, []Entry{bad, good})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("fetch error %v, want one containing %q", err, tc.want)
			}

			left, err := os.ReadDir(filepath.Join(dir, bad.Kind))
			if err != nil {
				t.Fatal(err)
			}

			if len(left) != 0 {
				t.Errorf("files left under %s after the refusal: %v, want none", bad.Kind, left)
			}

			if got := readStored(t, dir, good); !bytes.Equal(got, f.raw) {
				t.Errorf("the entry beside the refused one: %d bytes, want the %d served", len(got), len(f.raw))
			}
		})
	}
}

// Fetch stops at a cancelled context and stores nothing, and so does a
// download under one, so the request carries the context.
func TestFetchCancelled(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := Fetch(ctx, http.DefaultClient, dir, []Entry{f.film}); !errors.Is(err, context.Canceled) {
		t.Fatalf("fetch under a cancelled context: %v, want context.Canceled", err)
	}

	if err := fetch(ctx, http.DefaultClient, dir, f.film); !errors.Is(err, context.Canceled) {
		t.Fatalf("a download under a cancelled context: %v, want context.Canceled", err)
	}

	if _, err := os.Stat(filepath.Join(dir, f.film.Kind, f.film.Name)); !os.IsNotExist(err) {
		t.Errorf("stat of the file after a cancelled fetch: %v, want it absent", err)
	}
}

// skipRecorder keeps what Skip was given and passes the skip on to the real
// test.
type skipRecorder struct {
	testing.TB
	skipped string
}

func (r *skipRecorder) Skip(args ...any) {
	r.Helper()
	r.skipped = fmt.Sprint(args...)
	r.TB.Skip(args...)
}

// Dir skips, naming the variable, when it is unset, and returns it when set.
// The name is spelled out: other readers of the layout find the corpus by it.
func TestDir(t *testing.T) {
	t.Setenv("DITTOFS_CORPUS_DIR", "") // restores the variable at cleanup

	if err := os.Unsetenv("DITTOFS_CORPUS_DIR"); err != nil {
		t.Fatal(err)
	}

	rec := &skipRecorder{}
	reached := false

	t.Run("unset", func(t *testing.T) {
		rec.TB = t
		Dir(rec)
		reached = true
	})

	if reached || !strings.Contains(rec.skipped, "DITTOFS_CORPUS_DIR") {
		t.Errorf("Dir with DITTOFS_CORPUS_DIR unset: went on %v, skipped with %q; want a skip naming the variable", reached, rec.skipped)
	}

	want := t.TempDir()
	t.Setenv("DITTOFS_CORPUS_DIR", want)

	if got := Dir(t); got != want {
		t.Errorf("Dir with DITTOFS_CORPUS_DIR set: %q, want %q", got, want)
	}
}

// The pinned corpus is three source trees, a VM image and a film; only the
// VM image, with its zero runs, is repetitive; a .gz is stored decompressed,
// so its two hashes differ; and a tree built from a tag pins its git tree and
// the tar it stores, the target sweep's two releases among them.
func TestEntries(t *testing.T) {
	kinds := map[string]int{}
	tags := map[string]string{}

	for _, e := range Entries {
		kinds[e.Kind]++

		if e.Repetitive != (e.Kind == "vm") {
			t.Errorf("entry %s/%s: repetitive %v, want %v", e.Kind, e.Name, e.Repetitive, e.Kind == "vm")
		}

		switch {
		case e.Tag != "":
			tags[e.Name] = e.Tag

			if e.Download != ([32]byte{}) || e.Stored == ([32]byte{}) {
				t.Errorf("entry %s/%s from tag %s: download hash %x, stored %x; want none downloaded and the tar pinned", e.Kind, e.Name, e.Tag, e.Download, e.Stored)
			}

			if b, err := hex.DecodeString(e.Tree); err != nil || len(b) != 20 {
				t.Errorf("entry %s/%s from tag %s: tree %q, want a pinned 40-digit git tree id", e.Kind, e.Name, e.Tag, e.Tree)
			}
		case strings.HasSuffix(e.URL, ".gz") == (e.Download == e.Stored):
			t.Errorf("entry %s/%s from %s: download and stored hashes equal %v, want %v", e.Kind, e.Name, e.URL, e.Download == e.Stored, !strings.HasSuffix(e.URL, ".gz"))
		}
	}

	if want := map[string]int{"source": 3, "vm": 1, "media": 1}; !maps.Equal(kinds, want) {
		t.Errorf("pinned kinds %v, want %v", kinds, want)
	}

	if want := map[string]string{"linux-6.6-git.tar": "v6.6", "linux-6.6.1-git.tar": "v6.6.1"}; !maps.Equal(tags, want) {
		t.Errorf("entries built from a tag %v, want %v", tags, want)
	}
}

// gitIn runs git in dir with a fixed identity, an empty home, no user or
// system configuration or attributes and none of the caller's GIT_ variables,
// which a git hook running the tests would set, as Fetch runs it. It returns
// stdout only, so a warning never reaches what it returns.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()

	home := t.TempDir()

	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}

	cmd.Env = append(cmd.Env, "HOME="+home, "XDG_CONFIG_HOME="+home, "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@a", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@a")

	var stderr strings.Builder
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, stderr.String())
	}

	return string(out)
}

// tarHeaders reads a tar's regular files' headers and contents.
func tarHeaders(t *testing.T, path string) map[string]tarFile {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	out := map[string]tarFile{}
	tr := tar.NewReader(f)

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}

		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}

		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}

		if h.Typeflag == tar.TypeReg {
			out[h.Name] = tarFile{*h, string(body)}
		}
	}
}

type tarFile struct {
	header tar.Header
	body   string
}

// An entry with a tag is built by git archive from the tag's tree, under the
// one prefix and modification time every such entry shares, so a file two
// releases hold unchanged has the same header and bytes in both tars; the
// caller's git variables and configuration do not reach it; and a tar whose
// hash does not match is refused and leaves no file, nor the repository it
// was built from.
func TestFetchBuildsFromATag(t *testing.T) {
	if err := checkGit(); err != nil {
		t.Skip(err)
	}

	src := t.TempDir()
	gitIn(t, src, "init", "-q")

	for _, release := range []struct{ tag, changed string }{{"v1", "old"}, {"v2", "new"}} {
		for name, body := range map[string]string{"same.c": "kept", "changed.c": release.changed} {
			if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		gitIn(t, src, "add", ".")
		gitIn(t, src, "commit", "-q", "-m", release.tag)
		gitIn(t, src, "tag", "-a", "-m", release.tag, release.tag)
	}

	// The pins: the tag's tree archived as the entry's contract states.
	entry := func(tag string) Entry {
		out := gitIn(t, src, "-c", "tar.umask=0002", "archive", "--format=tar", "--prefix="+archivePrefix, "--mtime="+archiveMtime, tag+"^{tree}")
		tree := strings.TrimSpace(gitIn(t, src, "rev-parse", tag+"^{tree}"))
		return Entry{Kind: "source", Name: tag + ".tar", URL: "file://" + src, Tag: tag, Tree: tree, Stored: sha256.Sum256([]byte(out))}
	}
	v1, v2 := entry("v1"), entry("v2")

	// A caller whose git would leave changed.c out of every archive and would
	// work in another repository, as a hook running the tests does.
	home, victim := t.TempDir(), t.TempDir()
	attrs := filepath.Join(home, "attributes")

	if err := os.WriteFile(attrs, []byte("changed.c export-ignore\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[core]\n\tattributesFile = "+attrs+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("GIT_DIR", victim)

	dir := t.TempDir()
	if err := Fetch(t.Context(), http.DefaultClient, dir, []Entry{v1, v2}); err != nil {
		t.Fatalf("fetch from tags: %v", err)
	}

	if left, err := os.ReadDir(victim); err != nil || len(left) != 0 {
		t.Errorf("the caller's GIT_DIR after the fetch holds %v (err %v), want it untouched", left, err)
	}

	a, b := tarHeaders(t, filepath.Join(dir, "source", "v1.tar")), tarHeaders(t, filepath.Join(dir, "source", "v2.tar"))
	if same, changed := archivePrefix+"same.c", archivePrefix+"changed.c"; a[same].body != "kept" || !reflect.DeepEqual(a[same], b[same]) || a[changed].body != "old" || b[changed].body != "new" {
		t.Errorf("the releases' tars: same.c %+v and %+v, changed.c %q and %q; want same.c's header and bytes alike in both, changed.c old then new",
			a[same], b[same], a[changed].body, b[changed].body)
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	if err := fetch(cancelled, http.DefaultClient, t.TempDir(), v1); !errors.Is(err, context.Canceled) {
		t.Fatalf("a build from a tag under a cancelled context: %v, want context.Canceled", err)
	}

	bad := v2
	bad.Name, bad.Stored[0] = "bad.tar", bad.Stored[0]^1

	if err := Fetch(t.Context(), http.DefaultClient, dir, []Entry{bad}); err == nil || !strings.Contains(err.Error(), "stored SHA-256") {
		t.Fatalf("fetch of a tar that does not match: %v, want the stored hash refusal", err)
	}

	// A tag whose tree is not the pinned one is refused before its tar is
	// built, even when the tar's hash would match.
	moved := v2
	moved.Name, moved.Tree = "moved.tar", v1.Tree

	if err := Fetch(t.Context(), http.DefaultClient, dir, []Entry{moved}); err == nil || !strings.Contains(err.Error(), "has tree "+v2.Tree+", want "+v1.Tree) {
		t.Fatalf("fetch of a tag whose tree is not the pinned one: %v, want the tree refusal", err)
	}

	left, err := os.ReadDir(filepath.Join(dir, "source"))
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}

	if !slices.Equal(names, []string{"v1.tar", "v2.tar"}) {
		t.Errorf("files under source after the refusal: %v, want only v1.tar and v2.tar", names)
	}
}

// An entry whose kind or name is not one path element is refused before
// anything under dir is touched.
func TestFetchRefusesAPathName(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")

	if err := os.WriteFile(victim, []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, e := range []Entry{{Kind: "media", Name: "../victim"}, {Kind: "..", Name: "victim"}, {Kind: "media/x", Name: "film"}, {Kind: "media", Name: ""}} {
		if err := Fetch(t.Context(), http.DefaultClient, dir, []Entry{e}); err == nil || !strings.Contains(err.Error(), "one path element") {
			t.Errorf("fetch of kind %q name %q: %v, want the path refusal", e.Kind, e.Name, err)
		}
	}

	if b, err := os.ReadFile(victim); err != nil || string(b) != "kept" {
		t.Errorf("the file outside the kind directory after the refusals: %q, %v; want it kept", b, err)
	}
}

// TestCheckFile checks the open file the caller goes on to read: once other
// bytes are renamed over its path, CheckFile on the open file still passes
// with the old pin and leaves the offset where it was, while Check, which
// hashes by path, refuses.
func TestCheckFile(t *testing.T) {
	dir := t.TempDir()
	b := content()
	path := filepath.Join(dir, "k", "entry")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, append(slices.Clone(b), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}

	e := Entry{Kind: "k", Name: "entry", Stored: sha256.Sum256(b)}
	if err := CheckFile(f, e); err != nil {
		t.Fatalf("CheckFile over the open file's pinned bytes: %v, want nil", err)
	}
	if off, err := f.Seek(0, io.SeekCurrent); err != nil || off != 0 {
		t.Errorf("offset after CheckFile %d (%v), want 0", off, err)
	}

	if err := Check(dir, e); err == nil || !strings.Contains(err.Error(), "corpus k/entry: SHA-256") {
		t.Errorf("Check over the bytes renamed onto the path: %v, want a SHA-256 refusal", err)
	}
}
