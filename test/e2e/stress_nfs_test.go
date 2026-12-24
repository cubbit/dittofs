//go:build e2e && unix && stress

package e2e

import (
	"archive/tar"
	"bufio"
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/test/e2e/framework"
	"github.com/cubbit/dittofs/test/e2e/helpers"
)

// soakFor is how long the mounts' traffic runs.
const soakFor = 20 * time.Minute

// fioGrace is how long fio may run past soakFor's end, to lay out its files
// before its timed run and to close them after, before it is killed.
const fioGrace = 2 * time.Minute

// settleWithin is how long the node has, once the mounts are gone, to give
// back every pool's bytes and the goroutines the traffic started.
const settleWithin = 2 * time.Minute

// scrapeWithin is how long one read of the node's metrics may take, well
// under settleWithin, so a stalled read fails the soak rather than holding
// its waits.
const scrapeWithin = 10 * time.Second

// pollEvery is how often the soak reads the node's metrics while it waits.
const pollEvery = time.Second

// quietFor is how long the node's goroutine count must not fall before the
// soak counts its start: longer than the 30 seconds the node keeps an idle
// API connection, and its goroutine, open, so the connections the setup's
// API calls left are closed by then and cannot hide as many leaked ones.
const quietFor = 35 * time.Second

// quietWithin bounds the wait for quietFor without a fall, since each new low
// restarts that window: a count still falling by then fails the soak.
const quietWithin = quietFor + settleWithin

// The series the soak reads, as the node's metrics endpoint names them.
const (
	unmappedSeries   = "dittofs_adapter_unmapped_errors_total"
	panicsSeries     = "dittofs_adapter_handler_panics_total"
	reservedSeries   = "dittofs_memory_pool_reserved_bytes"
	goroutinesSeries = "go_goroutines"
)

// soakVersions are the NFS versions the soak mounts, each once, and the
// protocol label each one's requests count under.
var soakVersions = []struct{ vers, protocol string }{{"3", "nfs3"}, {"4.1", "nfs4"}}

// The node under kernel NFS traffic for soakFor: an NFSv3 and an NFSv4.1
// mount of one share each run fio's mixed random reads and writes, one job
// buffered with an fsync every 32 writes and one direct, beside a loop that
// untars a tree of small files and links into a directory of its own and
// removes it again. Then the traffic stops and the mounts are unmounted. The
// node then counts no error a table left unmapped and no handler panic, and,
// polled until both hold, every memory pool its metrics report holds zero
// reserved bytes and the node runs at most the goroutines it ran, quiet,
// before the mounts were made and after a first mount had every share
// served, which the mounts' connections, closing after the unmount, only
// delay.
//
// ponytail: the soak is bounded by its option's 45-minute timeout, so a leak
// too slow to show within 20 minutes passes it. Move it to the dedicated host,
// for hours, when a leak shows only past that.
//
// decision: the mounts run as root, admitted by a grant to everyone, as
// TestStressScenarios's do: what the soak checks is the node's state after
// the traffic, not who is admitted.
func TestStressNFSSoak(t *testing.T) {
	s := helpers.Start(t)
	if s.Metrics == "" {
		t.Fatal("the node logged no metrics listener to read the soak's series from")
	}
	if _, err := exec.LookPath("fio"); err != nil {
		t.Fatalf("the soak's load runs fio: %v", err)
	}
	sh := helpers.NewShare(t, "soak")
	helpers.Grant(t, sh, entity.Everyone.ID.String(), helpers.ReadWrite)
	tree := writeTree(t)

	start := servedGoroutines(t, s, func() {
		m, err := helpers.MountNFS(t, sh, soakVersions[0].vers, "sys")
		if err != nil {
			t.Fatalf("mounting %s over NFSv%s before the soak: %v", sh.Name, soakVersions[0].vers, err)
		}
		m.Unmount()
	})
	var mounts []*framework.Mount
	var dirs []string
	for _, v := range soakVersions {
		m, err := helpers.MountNFS(t, sh, v.vers, "sys")
		if err != nil {
			t.Fatalf("mounting %s over NFSv%s: %v", sh.Name, v.vers, err)
		}
		dir := filepath.Join(m.Path, "nfs"+v.vers)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("making the soak's directory through the NFSv%s mount: %v", v.vers, err)
		}
		mounts, dirs = append(mounts, m), append(dirs, dir)
	}

	until := time.Now().Add(soakFor)
	var wg sync.WaitGroup
	for i, v := range soakVersions {
		wg.Go(func() { runFio(t, until, v.vers, dirs[i]) })
		wg.Go(func() { untarLoop(t, until, v.vers, tree, dirs[i]) })
	}
	wg.Wait()
	for i, m := range mounts {
		m.Unmount()
		if framework.IsMounted(m.Path) {
			t.Fatalf("the NFSv%s mount at %s survived its unmount; its connections would read as a leak", soakVersions[i].vers, m.Path)
		}
	}

	// decision: no slack on the goroutine count: the scrape's own goroutines
	// count in the start's readings too, and a reading they raise is polled again.
	var last scraped
	for deadline := time.Now().Add(settleWithin); ; time.Sleep(pollEvery) {
		last = scrape(t, s.Metrics)
		if len(last.held(t)) == 0 && last.goroutines(t) <= start {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("%v after the mounts were unmounted the node runs %v goroutines, %v before they were made, and its pools hold %v; want at most the start and none held",
				settleWithin, last.goroutines(t), start, last.held(t))
			break
		}
	}
	t.Logf("the node runs %v goroutines, %v before the mounts were made", last.goroutines(t), start)
	for _, name := range []string{unmappedSeries, panicsSeries} {
		for labels, v := range last.family(t, name) {
			if v != 0 {
				t.Errorf("%s%s is %v after the soak, want 0", name, labels, v)
			}
		}
	}
	unmapped := last.family(t, unmappedSeries)
	for _, v := range soakVersions {
		if _, ok := unmapped[`{protocol="`+v.protocol+`"}`]; !ok {
			t.Errorf("%s has no sample under protocol %s, the label the node counts NFSv%s's errors under", unmappedSeries, v.protocol, v.vers)
		}
	}
}

// runFio runs fio's mixed load in a directory below dir until until, failing
// t when fio reports an error or still runs fioGrace past until, when it is
// killed. Its jobs run as threads, so the kill ends every one of them.
func runFio(t *testing.T, until time.Time, vers, dir string) {
	dir = filepath.Join(dir, "fio")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Errorf("making fio's directory over NFSv%s: %v", vers, err)
		return
	}
	secs := strconv.Itoa(max(1, int(time.Until(until).Seconds())))
	ctx, cancel := context.WithDeadline(t.Context(), until.Add(fioGrace))
	defer cancel()
	out, err := exec.CommandContext(ctx, "fio", "--directory="+dir, "--size=64m", "--rw=randrw",
		"--rwmixread=50", "--bsrange=4k-256k", "--ioengine=psync", "--time_based", "--runtime="+secs,
		"--thread", "--name=buffered", "--fsync=32", "--name=direct", "--direct=1").CombinedOutput()
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("still running %v past the soak's end: %w", fioGrace, err)
	}
	if err != nil {
		t.Errorf("fio over NFSv%s: %v\n%s", vers, err, out)
	}
}

// untarLoop extracts tree into a new directory below dir and removes it
// again, over and over until until, failing t on an error from either and
// when no round completed. A round the deadline cuts short is no error.
func untarLoop(t *testing.T, until time.Time, vers, tree, dir string) {
	ctx, cancel := context.WithDeadline(t.Context(), until)
	defer cancel()
	rounds := 0
	for ; ctx.Err() == nil; rounds++ {
		d := filepath.Join(dir, "tree-"+strconv.Itoa(rounds))
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Errorf("making untar round %d's directory over NFSv%s: %v", rounds, vers, err)
			return
		}
		out, err := exec.CommandContext(ctx, "tar", "-xf", tree, "-C", d).CombinedOutput()
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			t.Errorf("untar round %d over NFSv%s: %v\n%s", rounds, vers, err, out)
			return
		}
		if err := os.RemoveAll(d); err != nil {
			t.Errorf("removing untar round %d's tree over NFSv%s: %v", rounds, vers, err)
			return
		}
	}
	t.Logf("NFSv%s: %d untar rounds", vers, rounds)
	if rounds == 0 {
		t.Errorf("no untar round over NFSv%s completed within %v", vers, soakFor)
	}
}

// The tree the soak untars: treeFiles files of up to 64 KiB in each of
// treeDirs directories, and in each a symbolic and a hard link to its first
// file.
const (
	treeDirs  = 20
	treeFiles = 50
)

// writeTree writes the tar archive of the tree, its sizes and bytes from a
// fixed seed, under t's temporary directory and returns its path.
func writeTree(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tree.tar")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	src := rand.NewChaCha8([32]byte{})
	r := rand.New(src)
	w := tar.NewWriter(f)
	buf := make([]byte, 64<<10)
	mtime := time.Unix(1_000_000_000, 0)
	for d := range treeDirs {
		dir := fmt.Sprintf("d%02d/", d)
		hdrs := []*tar.Header{{Typeflag: tar.TypeDir, Name: dir, Mode: 0o755, ModTime: mtime}}
		for i := range treeFiles {
			hdrs = append(hdrs, &tar.Header{Typeflag: tar.TypeReg, Name: fmt.Sprintf("%sf%02d", dir, i),
				Mode: 0o644, Size: int64(r.IntN(len(buf) + 1)), ModTime: mtime})
		}
		hdrs = append(hdrs,
			&tar.Header{Typeflag: tar.TypeSymlink, Name: dir + "symlink", Linkname: "f00", ModTime: mtime},
			&tar.Header{Typeflag: tar.TypeLink, Name: dir + "hardlink", Linkname: dir + "f00"})
		for _, h := range hdrs {
			if err := w.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
			_, _ = src.Read(buf[:h.Size])
			if _, err := w.Write(buf[:h.Size]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// scraped is one read of the node's metrics endpoint: each sample's value by
// its series' name, then by its labels as the exposition writes them, "" for
// none.
type scraped map[string]map[string]float64

// scrape reads the node's metrics at addr once, failing t when it cannot
// within scrapeWithin.
func scrape(t *testing.T, addr string) scraped {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), scrapeWithin)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("reading the node's metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reading the node's metrics: %s", resp.Status)
	}
	s := scraped{}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		// The series' name, its labels, a space, then the sample's value.
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			t.Fatalf("reading the node's metrics: the line %q has no value", line)
		}
		v, err := strconv.ParseFloat(line[i+1:], 64)
		if err != nil {
			t.Fatalf("reading the node's metrics: the line %q: %v", line, err)
		}
		name, labels := line[:i], ""
		if j := strings.IndexByte(name, '{'); j >= 0 {
			name, labels = name[:j], name[j:]
		}
		if s[name] == nil {
			s[name] = map[string]float64{}
		}
		s[name][labels] = v
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("reading the node's metrics: %v", err)
	}
	return s
}

// family is every sample of the series name, by its labels, failing t when
// the scrape holds none: a series renamed or never registered must not read
// as zero.
func (s scraped) family(t *testing.T, name string) map[string]float64 {
	t.Helper()
	if len(s[name]) == 0 {
		t.Fatalf("the node's metrics hold no sample of %s", name)
	}
	return s[name]
}

// goroutines is the node's goroutine count, failing t when the scrape holds
// no unlabelled sample of it.
func (s scraped) goroutines(t *testing.T) float64 {
	t.Helper()
	v, ok := s.family(t, goroutinesSeries)[""]
	if !ok {
		t.Fatalf("the node's metrics hold no unlabelled sample of %s", goroutinesSeries)
	}
	return v
}

// quietGoroutines is the node's goroutine count at addr once it has not
// fallen for quietFor, polled every pollEvery, failing t when it still falls
// after quietWithin.
func quietGoroutines(t *testing.T, addr string) float64 {
	t.Helper()
	first := scrape(t, addr).goroutines(t)
	low, since, deadline := first, time.Now(), time.Now().Add(quietWithin)
	for time.Since(since) < quietFor {
		if time.Now().After(deadline) {
			t.Fatalf("within %v the node's goroutines, %v at first and %v at their lowest, never went %v without a fall",
				quietWithin, first, low, quietFor)
		}
		time.Sleep(pollEvery)
		if g := scrape(t, addr).goroutines(t); g < low {
			low, since = g, time.Now()
		}
	}
	return low
}

// servedGoroutines is the quiet goroutine count of s, none of whose shares is
// served yet, once serve has served them: the first mount serves every share,
// and the next sweep of the open state then starts one goroutine in each,
// which runs its pending releases again for as long as the share is served. It
// fails t when the count has not risen by one a share within settleWithin.
//
// decision: both counts are quiet ones. A connection of the setup's still
// open in a single reading before serve hides the rise, and one of serve's
// still open after it reads as the rise.
func servedGoroutines(t *testing.T, s helpers.Server, serve func()) float64 {
	t.Helper()
	shares := 0
	for _, err := range s.API.Shares().List(t.Context(), nil) {
		if err != nil {
			t.Fatalf("listing the node's shares: %v", err)
		}
		shares++
	}
	before := quietGoroutines(t, s.Metrics)
	serve()
	for deadline := time.Now().Add(settleWithin); ; {
		g := quietGoroutines(t, s.Metrics)
		if g >= before+float64(shares) {
			return g
		}
		if time.Now().After(deadline) {
			t.Fatalf("%v after the first mount the node runs %v goroutines, %v before it; want one more for each of its %d shares",
				settleWithin, g, before, shares)
		}
	}
}

// held names each memory pool the node's metrics report holding reserved
// bytes, with its bytes.
//
// decision: only the pools with a series are read. NFS's read buffer pool is
// the adapter's own budget and exports none, so a buffer it never takes back
// passes the soak. Read it here once it exports a series.
func (s scraped) held(t *testing.T) []string {
	t.Helper()
	var held []string
	for labels, v := range s.family(t, reservedSeries) {
		if v != 0 {
			held = append(held, fmt.Sprintf("%s %v", labels, v))
		}
	}
	slices.Sort(held)
	return held
}
