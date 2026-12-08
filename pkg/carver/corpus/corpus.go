// Package corpus is the carver's pinned corpus of real files: source trees,
// a VM image and a film, fetched once into one directory and pinned by their
// hashes, so a run over them reads the bytes the last run read. Only tests and
// its fetch command import it; no per-change check needs it, and one that does
// skips when the directory is not given.
//
// The layout is the contract other readers rely on: each file sits at
// $DITTOFS_CORPUS_DIR/<kind>/<name>, the kinds source, vm and media.
package corpus

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// envDir names the environment variable holding the corpus directory.
const envDir = "DITTOFS_CORPUS_DIR"

// Dir returns DITTOFS_CORPUS_DIR, skipping tb, naming the variable, when it is
// unset or empty. A file missing from a set directory fails the test that
// opens it.
func Dir(tb testing.TB) string {
	tb.Helper()

	dir := os.Getenv(envDir)
	if dir == "" {
		tb.Skip(envDir + " is not set: fill a directory with " +
			"go run ./pkg/carver/corpus/fetch <dir> and set " + envDir + " to it")
	}

	return dir
}

// Entry is one pinned corpus file.
type Entry struct {
	Kind, Name, URL  string
	Download, Stored [32]byte // SHA-256 of what is downloaded and of the file stored
	Repetitive       bool     // has repetitive regions, such as zero runs

	// Tag, when set, builds the file rather than downloading it: git archive
	// of the tag's tree from the repository at URL, under archivePrefix and
	// archiveMtime, which needs git 2.40 or later on PATH. Download is then
	// zero, since what the fetch receives is a git pack, and Stored pins the
	// tar, so a git whose tar format differs is refused by its hash.
	Tag string

	// Tree pins the git tree id of Tag's commit, checked before the tar is
	// built, so a refusal tells a different upstream tree from a git whose
	// tar differs, and the pin can be checked against the upstream tag
	// without building the tar.
	Tree string
}

// Every tar built from a tag shares one prefix and one modification time, so
// a file two releases hold unchanged has the same tar header and bytes in
// both; the release's own tarballs differ in every header.
const (
	archivePrefix = "linux/"
	archiveMtime  = "2023-11-28T00:00:00Z"
)

// Entries is the pinned corpus. An entry whose URL ends in .gz is stored
// decompressed.
var Entries = []Entry{
	{
		// The Linux 6.6 source tarball, about 1.4 GB once decompressed, which a
		// 1 GiB file of source needs.
		Kind: "source", Name: "linux-6.6.tar",
		URL:      "https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-6.6.tar.gz",
		Download: sum("3c88ff4648122e81832b7067be6456ef28e119b64649a29e84f7f04691e489f9"),
		Stored:   sum("f7e99bfe7afbfca53b1beab2bcde4614d1d98b2a6bcc46ef7eec8ff482eb7b4e"),
	},

	{
		// Linux 6.6 and its next patch release, 6.6.1, built alike from their
		// tags, so the unchanged files of the next release repeat byte for byte.
		Kind: "source", Name: "linux-6.6-git.tar",
		URL:    linuxStable,
		Tag:    "v6.6",
		Tree:   "4caeea940e653b2c49a95640aaf2dedb31521c51",
		Stored: sum("3f252bc31cb4ecacd2d1304865ac15bb2e395666441e6a8c7fb64fd838fc80a5"),
	},

	{
		Kind: "source", Name: "linux-6.6.1-git.tar",
		URL:    linuxStable,
		Tag:    "v6.6.1",
		Tree:   "193bfd30f161d3f6347edb621d57909a0161f076",
		Stored: sum("0b91dd18623ccdf2bed465e6affe0c2479212f62ea07a351d185422ff81f6cc7"),
	},
	{
		// A dated Debian 12 generic cloud raw image: zero runs, filesystem
		// metadata, binaries and text.
		Kind: "vm", Name: "debian-12-genericcloud-amd64.raw",
		URL:        "https://cloud.debian.org/images/cloud/bookworm/20261117-2665/debian-12-genericcloud-amd64-20261117-2665.raw",
		Download:   sum("3a46979f06ce16670ed7156e3ee1ee7507b145b487d97c57ca74227da68f64aa"),
		Stored:     sum("3a46979f06ce16670ed7156e3ee1ee7507b145b487d97c57ca74227da68f64aa"),
		Repetitive: true,
	},
	{
		// The Blender Foundation's open film Big Buck Bunny, 1080p at 30 fps.
		Kind: "media", Name: "big-buck-bunny-1080p.mp4",
		URL:      "https://archive.org/download/bbb_sunflower_1080p_30fps_normal/bbb_sunflower_1080p_30fps_normal.mp4",
		Download: sum("ae51005850b0ff757fe60c3dd7a12d754d3cd2397d87d939b55235e457f97658"),
		Stored:   sum("ae51005850b0ff757fe60c3dd7a12d754d3cd2397d87d939b55235e457f97658"),
	},
}

// linuxStable is the Linux stable tree, which holds both the mainline and the
// patch release tags.
const linuxStable = "https://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git"

// sum decodes a pinned SHA-256 written in hex.
func sum(h string) [32]byte {
	var s [32]byte
	if n, err := hex.Decode(s[:], []byte(h)); err != nil || n != len(s) {
		panic(fmt.Sprintf("corpus: pinned hash %q is not a SHA-256", h))
	}

	return s
}

// Fetch stores each entry at <dir>/<kind>/<name>, downloading it unless a file
// there already has its stored hash, and refuses one whose hashes do not
// match. A stored file that differs is removed before it is fetched again, so
// a refused entry leaves no file under its name; the other entries are still
// fetched, and every refusal is returned. Once ctx is cancelled, no further
// entry is fetched.
func Fetch(ctx context.Context, client *http.Client, dir string, entries []Entry) error {
	var errs []error

	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}

		if err := fetch(ctx, client, dir, e); err != nil {
			errs = append(errs, fmt.Errorf("corpus %s/%s: %w", e.Kind, e.Name, err))
		}
	}

	return errors.Join(errs...)
}

func fetch(ctx context.Context, client *http.Client, dir string, e Entry) error {
	if !plainName(e.Kind) || !plainName(e.Name) {
		return errors.New("kind and name must each be one path element")
	}

	kindDir := filepath.Join(dir, e.Kind)
	path := filepath.Join(kindDir, e.Name)

	switch got, err := hashFile(path); {
	case err == nil && got == e.Stored:
		return nil
	case err == nil:
		if err := os.Remove(path); err != nil {
			return err
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}

	if err := os.MkdirAll(kindDir, 0o755); err != nil {
		return err
	}

	// One temporary name per entry, so a fetch killed part-way leaves at most
	// one partial file, which the next fetch truncates.
	tmp, err := os.OpenFile(filepath.Join(kindDir, "."+e.Name+".part"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}

	defer func() { _ = os.Remove(tmp.Name()) }() // a no-op once renamed

	if e.Tag != "" {
		err = archive(ctx, e, tmp)
	} else {
		err = download(ctx, client, e, tmp)
	}

	if err != nil {
		_ = tmp.Close()
		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), path)
}

// download writes e's file to f and checks both of its hashes.
//
// ponytail: does not resume a partial download; a fetch that fails part-way
// starts the file over. Resume with a range request if a fetch on the
// reference box fails part-way more than once.
func download(ctx context.Context, client *http.Client, e Entry, f *os.File) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.URL, nil)
	if err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", e.URL, resp.Status)
	}

	downloaded, stored := sha256.New(), sha256.New()
	body := io.TeeReader(resp.Body, downloaded)

	src := body
	if strings.HasSuffix(e.URL, ".gz") {
		zr, err := gzip.NewReader(body)
		if err != nil {
			return err
		}

		src = zr
	}

	if _, err := io.Copy(io.MultiWriter(f, stored), src); err != nil {
		return err
	}

	if got := [32]byte(downloaded.Sum(nil)); got != e.Download {
		return fmt.Errorf("downloaded SHA-256 %x, want %x", got, e.Download)
	}

	if got := [32]byte(stored.Sum(nil)); got != e.Stored {
		return fmt.Errorf("stored SHA-256 %x, want %x", got, e.Stored)
	}

	return f.Sync()
}

// archive writes e's tar to f, built by git archive from the tree of e's tag,
// once that tree is e's pinned tree, and checks its stored hash. git checks
// every object of the fetched pack. The tag is fetched into a bare repository beside
// f under one name per entry, so a fetch killed part-way leaves at most one,
// which the next fetch removes; it is removed once the tar is written. git
// runs with no user or system configuration, no templates and none of the
// caller's GIT_ variables, so neither a setting nor an attributes file outside
// the tree changes the tar, and the umask is pinned at git's default. git
// speaks only https, or file for a local repository, and asks no one for a
// password. A transfer slower than 1 KB/s for a minute fails the fetch rather
// than hanging it, as the download's header timeout does.
func archive(ctx context.Context, e Entry, f *os.File) error {
	if err := checkGit(); err != nil {
		return err
	}

	repo := filepath.Join(filepath.Dir(f.Name()), "."+e.Name+".git")
	if err := os.RemoveAll(repo); err != nil {
		return err
	}

	defer func() { _ = os.RemoveAll(repo) }()

	env := []string{"HOME=" + repo, "XDG_CONFIG_HOME=" + repo, "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=https:file", "GIT_HTTP_LOW_SPEED_LIMIT=1000", "GIT_HTTP_LOW_SPEED_TIME=60"}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "XDG_CONFIG_HOME=") && !strings.HasPrefix(kv, "SSH_ASKPASS=") {
			env = append(env, kv)
		}
	}

	git := func(stdout io.Writer, args ...string) error {
		var stderr strings.Builder

		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
		cmd.Env, cmd.Stdout, cmd.Stderr = env, stdout, &stderr
		cmd.WaitDelay = 10 * time.Second // a helper git started keeps the pipes open after a cancel

		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}

		return nil
	}

	if err := os.Mkdir(repo, 0o755); err != nil {
		return err
	}

	if err := git(nil, "init", "-q", "--bare", "--template="); err != nil {
		return err
	}

	if err := git(nil, "-c", "transfer.fsckObjects=true", "fetch", "-q", "--depth=1", "--no-tags", e.URL, "refs/tags/"+e.Tag); err != nil {
		return err
	}

	var tree strings.Builder
	if err := git(&tree, "rev-parse", "--verify", "FETCH_HEAD^{tree}"); err != nil {
		return err
	}

	if got := strings.TrimSpace(tree.String()); got != e.Tree {
		return fmt.Errorf("tag %s has tree %s, want %s", e.Tag, got, e.Tree)
	}

	stored := sha256.New()
	if err := git(io.MultiWriter(f, stored), "-c", "tar.umask=0002", "archive", "--format=tar",
		"--prefix="+archivePrefix, "--mtime="+archiveMtime, "FETCH_HEAD^{tree}"); err != nil {
		return err
	}

	if got := [32]byte(stored.Sum(nil)); got != e.Stored {
		return fmt.Errorf("stored SHA-256 %x, want %x", got, e.Stored)
	}

	return f.Sync()
}

// checkGit refuses a git missing from PATH, or older than 2.40, the first
// whose archive takes --mtime, naming what building from a tag needs.
func checkGit() error {
	out, err := exec.Command("git", "version").Output()
	if err != nil {
		return fmt.Errorf("building an entry from a tag needs git 2.40 or later on PATH: %w", err)
	}

	// "git version 2.39.5 (Apple Git-154)"
	v := strings.Fields(string(out))
	if len(v) >= 3 {
		if n := strings.SplitN(v[2], ".", 3); len(n) >= 2 {
			major, err1 := strconv.Atoi(n[0])
			minor, err2 := strconv.Atoi(n[1])
			if err1 == nil && err2 == nil && (major > 2 || major == 2 && minor >= 40) {
				return nil
			}
		}
	}

	return fmt.Errorf("building an entry from a tag needs git 2.40 or later, have %q", strings.TrimSpace(string(out)))
}

// Check refuses the file at <dir>/<kind>/<name> unless its bytes have e's
// stored hash. It is for a caller that checks the pin once and reads the
// file later by opening its path again.
func Check(dir string, e Entry) error {
	got, err := hashFile(filepath.Join(dir, e.Kind, e.Name))
	if err != nil {
		return err
	}

	return pinned(e, got)
}

// CheckFile refuses f, the open file of entry e, unless its bytes have e's
// stored hash. It hashes through ReadAt, leaving f's offset alone, so a caller
// that goes on to read f reads the file it checked even if another file is
// later put at its path. It does not guard against writes into f itself.
func CheckFile(f *os.File, e Entry) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}

	got, err := hashReader(io.NewSectionReader(f, 0, fi.Size()))
	if err != nil {
		return err
	}

	return pinned(e, got)
}

// pinned refuses got unless it is e's stored hash.
func pinned(e Entry, got [32]byte) error {
	if got != e.Stored {
		return fmt.Errorf("corpus %s/%s: SHA-256 %x, want %x", e.Kind, e.Name, got, e.Stored)
	}

	return nil
}

// hashFile returns the SHA-256 of the file at path.
func hashFile(path string) ([32]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, err
	}

	defer func() { _ = f.Close() }()

	return hashReader(f)
}

// hashReader returns the SHA-256 of what r yields.
func hashReader(r io.Reader) ([32]byte, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return [32]byte{}, err
	}

	return [32]byte(h.Sum(nil)), nil
}

// plainName reports whether s is one path element inside its directory.
func plainName(s string) bool {
	return filepath.IsLocal(s) && filepath.Base(s) == s
}
