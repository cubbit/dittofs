package node_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// seamed builds a harness whose journals reach their device through a seam
// the test drives faults on, a journal of maxBytes bytes over segments of
// 1 MiB — small enough to fill, with the spare target the conformance
// fixtures use, so a roll finds a spare. The seam wraps the real device
// directory: every call reaches the real files.
func seamed(t *testing.T, maxBytes int64) (*nodetest.Harness, *kit.Seam) {
	t.Helper()
	return seamedWith(t, maxBytes)
}

// seamedWith is seamed over extra harness options, for a check whose subject
// is the journal's metrics rather than the metadata store: an in-memory store
// keeps a parallel suite's disk for the journals.
func seamedWith(t *testing.T, maxBytes int64, opts ...nodetest.Option) (*nodetest.Harness, *kit.Seam) {
	t.Helper()
	var seam *kit.Seam
	opts = append(opts, nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		s, err := kit.NewSeam(cfg.Bootstrap.Journals[0].Path)
		if err != nil {
			return nil, err
		}
		seam = s
		cfg.Journal = append(cfg.Journal, journal.WithStorage(s.FS()), journal.WithSettings(fillSettings(maxBytes)))
		return node.New(cfg)
	}))
	h := nodetest.New(t, opts...)
	if seam == nil {
		t.Fatal("the harness built no node, so the seam was never made")
	}
	return h, seam
}

// jscrape scrapes the node's metrics listener into a family of series: name
// to the samples' labels (as k=v pairs, joined) and their values. The
// client bound is a generous real-time backstop, never the assertion: the
// deadline the collector omits by runs on the node's injected clock.
func jscrape(t *testing.T, h *nodetest.Harness) map[string]map[string]float64 {
	t.Helper()
	out, err := jscrapeErr(t, h)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func jscrapeErr(t *testing.T, h *nodetest.Harness) (map[string]map[string]float64, error) {
	t.Helper()
	_, met := h.Node().Addrs()
	// A bounded real-time wait: the scrape either answers within a
	// generous bound or the deadline it omits by is broken.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s/metrics", met), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the metrics listener answered %d", resp.StatusCode)
	}
	return parseExposition(t, resp.Body), nil
}

// parseExposition reads the Prometheus text format into a series family.
func parseExposition(t *testing.T, r io.Reader) map[string]map[string]float64 {
	t.Helper()
	body, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read the scrape: %v", err)
	}
	out := map[string]map[string]float64{}
	for _, line := range strings.Split(string(body), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// The sample's shape is "name value" bare, or "name{labels} value":
		// the name ends at the label block or the value, whichever comes
		// first.
		name, rest := line, ""
		if i := strings.IndexByte(line, '{'); i >= 0 {
			name, rest = line[:i], line[i:]
		} else if n, r, ok := strings.Cut(line, " "); ok {
			name, rest = n, r
		} else {
			t.Fatalf("parse the exposition line %q", line)
		}
		labels := ""
		value := rest
		if strings.HasPrefix(rest, "{") {
			end := strings.Index(rest, "}")
			if end < 0 {
				t.Fatalf("parse the exposition line %q", line)
			}
			for _, pair := range strings.Split(rest[1:end], ",") {
				k, v, ok := strings.Cut(pair, "=")
				if !ok {
					t.Fatalf("parse the label %q of %q", pair, line)
				}
				labels += k + "=" + strings.Trim(v, `"`) + ","
			}
			value = rest[end+2:]
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			t.Fatalf("parse the value of %q: %v", line, err)
		}
		if out[name] == nil {
			out[name] = map[string]float64{}
		}
		out[name][labels] = v
	}
	return out
}

// moved returns how much the journal series' one sample rose between two
// scrapes of the node's one device, failing when either scrape lacks it.
func moved(t *testing.T, series string, before, after map[string]map[string]float64) float64 {
	t.Helper()
	b, ok := at(t, before, series)
	if !ok {
		t.Fatalf("no sample of %s in the first scrape", series)
	}
	a, ok := at(t, after, series)
	if !ok {
		t.Fatalf("no sample of %s in the second scrape", series)
	}
	return a - b
}

// at returns the sample of one journal's series in one scrape, over the
// harness's one device's identity.
func at(t *testing.T, scr map[string]map[string]float64, series string) (float64, bool) {
	t.Helper()
	vals, ok := scr[series]
	if !ok {
		return 0, false
	}
	if len(vals) != 1 {
		t.Fatalf("series %s holds %d samples over one journal, want 1: %v", series, len(vals), vals)
	}
	for _, v := range vals {
		return v, true
	}
	return 0, true
}

// jwrite writes p at off of f of share s through the node's engine, as the
// node's own writes do. The engine wraps every journal refusal of a write
// below the filesystem - a capacity refusal, a spill flat of spares - into
// one retry-later error, so a caller that wants to tell one from another
// polls the series each names instead of unwrapping it.
func jwrite(t *testing.T, h *nodetest.Harness, s entity.ShareID, f entity.FileID, off int64, p []byte) error {
	t.Helper()
	_, err := h.Node().Engine().Write(t.Context(), s, f, off, p, engine.WriteOpts{})
	return err
}

func jcommit(t *testing.T, h *nodetest.Harness, s entity.ShareID, f entity.FileID) error {
	t.Helper()
	_, _, err := h.Node().Engine().Commit(t.Context(), s, f, 0, 0)
	return err
}

// fillToTheMaximum writes chunks of 256 KiB at file until a write is refused
// with anything but retry-later for capacity, and returns the bytes written
// before it and that refusal: a retry-later is a spare still being made, and
// the chunk is written again. The bound is a real-time backstop, never the
// assertion.
func fillToTheMaximum(t *testing.T, h *nodetest.Harness, s entity.ShareID, f entity.FileID) (int64, error) {
	t.Helper()
	const chunk = 256 << 10
	deadline := time.Now().Add(60 * time.Second)
	var off int64
	for off < 128*chunk {
		err := jwrite(t, h, s, f, off, pattern(fmt.Sprint("fill", off/chunk), chunk))
		var delay *vfserr.Delay
		switch {
		case err == nil:
			off += chunk
		case errors.As(err, &delay) && delay.Cause == vfserr.DelayCapacity:
			if time.Now().After(deadline) {
				t.Fatalf("write at %d was retried-later for 60s: %v", off, err)
			}
			time.Sleep(time.Millisecond) // a pause between polls of the real condition
		default:
			return off, err
		}
	}
	t.Fatalf("%d bytes written into a journal of %d bytes were never refused", off, int64(fillMax))
	return off, nil
}

// Every condition a metric names that a node can reach without the offload
// and syncer calls moves its series, read from the node's real metrics
// listener. Conditions that need those calls, or a counter the journal does
// not maintain yet, are skipped with their reason.
func TestJournalSeriesMoveWithEachCondition(t *testing.T) {
	t.Parallel()
	t.Run("refused reservation", func(t *testing.T) {
		t.Parallel()
		h, _ := seamed(t, fillMax)
		started(t, h)
		sh := addShare(t, h)
		file := createFiles(t, h, sh, 1)[0]
		caughtUp(t, h)
		before := jscrape(t, h)

		// Fill the journal until its maximum refuses a write. A spare still
		// being made answers retry-later, and the fill writes the same chunk
		// again; the refusal the row reaches is the maximum's no space,
		// after the journal took at least a segment of content: a journal
		// sized past its spare targets refuses nothing at its maximum
		// before then, so a refusal earlier is some other limit's.
		accepted, err := fillToTheMaximum(t, h, sh.ID, file.ID)
		if !errors.Is(err, vfserr.ErrNoSpace) || !strings.Contains(err.Error(), "the journal limit") {
			t.Fatalf("the fill's refusal = %v after %d bytes, want no space naming the journal's limit", err, accepted)
		}
		if accepted < 1<<20 {
			t.Fatalf("the journal's limit refused the fill after %d bytes, want at least a segment of 1 MiB written first", accepted)
		}
		after := jscrape(t, h)
		if v := moved(t, "dittofs_journal_reservation_refused_total", before, after); v < 1 {
			t.Errorf("dittofs_journal_reservation_refused_total moved by %v over a refused reservation, want it to rise", v)
		}
	})
	t.Run("sync failure", func(t *testing.T) {
		t.Parallel()
		h, seam := seamed(t, 8<<20)
		started(t, h)
		sh := addShare(t, h)
		files := createFiles(t, h, sh, 2)
		caughtUp(t, h)
		before := jscrape(t, h)

		if err := writeSpared(t, h, sh.ID, files[0].ID, 0, pattern("sync", 4096)); err != nil {
			t.Fatal(err)
		}
		if err := jcommit(t, h, sh.ID, files[0].ID); err != nil {
			t.Fatal(err)
		}
		after := jscrape(t, h)
		if v := moved(t, "dittofs_journal_written_bytes_total", before, after); v < 4096 {
			t.Errorf("dittofs_journal_written_bytes_total moved by %v over a 4096-byte write, want it to rise", v)
		}
		if v := moved(t, "dittofs_journal_syncs_total", before, after); v < 1 {
			t.Errorf("dittofs_journal_syncs_total moved by %v over a committed write, want it to rise", v)
		}

		if err := seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, errors.New("an injected sync failure"))); err != nil {
			t.Fatal(err)
		}
		if err := jwrite(t, h, sh.ID, files[1].ID, 0, pattern("failed", 4096)); err != nil {
			t.Fatal(err)
		}
		_ = jcommit(t, h, sh.ID, files[1].ID) // fails or re-appends: the counter, not the answer, is the check
		seam.SetFault(nil)
		if err := jcommit(t, h, sh.ID, files[1].ID); err != nil {
			t.Fatal(err)
		}
		after = jscrape(t, h)
		if v := moved(t, "dittofs_journal_sync_failures_total", before, after); v < 1 {
			t.Errorf("dittofs_journal_sync_failures_total moved by %v over a sync failed at storage, want it to rise", v)
		}
	})
	t.Run("corrupt extent, data loss", func(t *testing.T) {
		t.Parallel()
		h, seam := seamed(t, 8<<20)
		started(t, h)
		sh := addShare(t, h)
		file := createFiles(t, h, sh, 1)[0]
		caughtUp(t, h)
		payload := pattern("corrupt", 4096)
		// The first write is made spared: a pool still making one of the
		// journal's spare segments answers the same retry-later for capacity,
		// and the row waits that legitimate answer out rather than failing it.
		if err := writeSpared(t, h, sh.ID, file.ID, 0, payload); err != nil {
			t.Fatal(err)
		}
		if err := jcommit(t, h, sh.ID, file.ID); err != nil {
			t.Fatal(err)
		}
		caughtUp(t, h)
		before := jscrape(t, h)

		// Flip a payload byte behind the journal's back, through the seam,
		// then read: the read drops the extent as corrupt with its offloaded
		// bit unset, and the counter is read once the read returns. This leg
		// checks the series is reachable from the node's listener, not the
		// ordering: it passes on timing alone without the count made before
		// Corrupt returns, which durability's
		// TestCorruptCountsTheLossWhenCorruptReturns guards.
		flipPayloadByte(t, seam, payload)
		got := make([]byte, len(payload))
		n, rerr := h.Node().Engine().Read(t.Context(), sh.ID, file.ID, 0, got)
		if rerr == nil && n == len(payload) && bytes.Equal(got, payload) {
			t.Fatal("the read returned the original bytes after one was flipped: it did not verify the record")
		}
		after := jscrape(t, h)
		dataLoss := func(m map[string]map[string]float64) float64 {
			for labels, v := range m["dittofs_journal_corrupt_extents_total"] {
				if strings.Contains(labels, "outcome=data_loss,") {
					return v
				}
			}
			return 0
		}
		if got := dataLoss(after) - dataLoss(before); got < 1 {
			t.Errorf("dittofs_journal_corrupt_extents_total{outcome=data_loss} moved by %v over a read of a corrupt dirty extent, want it to rise", got)
		}
	})
	t.Run("corrupt extent, repairable", func(t *testing.T) {
		t.Parallel()
		t.Skip("needs the offload pass that marks an extent offloaded, which the node never runs: the synced-side share of this counter reaches a node test with the syncer and offload work")
	})
	t.Run("descriptor counters", func(t *testing.T) {
		t.Parallel()
		h, _ := seamed(t, 8<<20)
		started(t, h)

		// A node's descriptor budget is the process default, so the overrun
		// behaviour is driven at the journal tier. This tier proves both
		// counters reach the listener, one sample per kind.
		scr := jscrape(t, h)
		for _, series := range []string{
			"dittofs_journal_descriptor_overruns_total",
			"dittofs_journal_descriptor_open_failures_total",
		} {
			vals, ok := scr[series]
			if !ok {
				t.Errorf("the scrape has no series %s", series)
				continue
			}
			if len(vals) != 2 {
				t.Errorf("%s holds %d samples, want one per kind: %v", series, len(vals), vals)
			}
			for _, kind := range []string{"read", "write"} {
				found := false
				for labels := range vals {
					found = found || strings.Contains(labels, "kind="+kind+",")
				}
				if !found {
					t.Errorf("%s has no kind=%s sample: %v", series, kind, vals)
				}
			}
		}
	})
	t.Run("fill", func(t *testing.T) {
		t.Parallel()
		t.Skip("Fill is the syncer's call, which the node never runs without the offload work: filled_bytes and fill_refused reach a node test with it")
	})
	t.Run("rejected segment", func(t *testing.T) {
		t.Parallel()
		h, seam := seamed(t, 8<<20)
		started(t, h)

		// A real segment of another journal, synced by its own writer.
		other := journaltest.NewUnwatched(t)
		id := journaltest.File(0)
		foreign := pattern("foreign", 4096)
		if _, err := other.Share(0).WriteAt(t.Context(), id, 0, foreign, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := other.Share(0).Sync(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		data, dir, err := foreignSegment(other, foreign)
		if err != nil {
			t.Fatalf("read the other journal's segment: %v", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()

		// Plant it under an id this journal has not used, as a file someone
		// copied in: the open beside it refuses to attach it.
		if err := plant(t, seam, fmt.Sprintf("%020d.seg", newestID(t, seam)+8), data); err != nil {
			t.Fatal(err)
		}
		h.Restart(t)
		started(t, h)
		after := jscrape(t, h)
		if v, ok := at(t, after, "dittofs_journal_rejected_segments"); !ok || v < 1 {
			t.Errorf("dittofs_journal_rejected_segments = %v (sample present %v) after an open beside a foreign segment, want it to count the rejection", v, ok)
		}
	})
	t.Run("torn tail", func(t *testing.T) {
		t.Parallel()
		t.Skip("a torn tail is counted by the open that truncates it, so a node test needs a crash under the running journal and a reopen over what it left; the sanctioned node restart stops the journal cleanly first, and a node stop after the seam's crash fails on the files the crash closed, so the reopen a torn tail needs is not reachable from a node test until a stop tolerates a crashed journal; the journal's own conformance drives the counter, whose series this change exports")
	})
}

// More shares than the top-n bound appear as share labels only when they
// are worst by that gauge, the unlabelled sum covers every share, and a
// change of worst between two scrapes is followed.
func TestJournalSeriesShareWorstN(t *testing.T) {
	t.Parallel()
	h, _ := seamed(t, 64<<20)
	started(t, h)
	configure(t, h, storeA)
	names := make([]string, 21)
	for i := range names {
		names[i] = fmt.Sprintf("s%d", i)
	}
	shares := createShares(t, h, storeA, names...)
	shFiles := make([]entity.File, len(shares))
	// createFiles also writes the admin, whose record exists after the
	// first share, so the first share makes the admin and the rest take
	// their grant and their one file from the same shape it uses.
	shFiles[0] = createFiles(t, h, shares[0], 1)[0]
	cp := h.Store().ControlPlane()
	for i, sh := range shares[1:] {
		if _, err := cp.SetGrant(t.Context(), entity.ShareGrant{Share: sh.ID, Principal: anAdmin.Principal, Access: entity.AccessAdmin}, 0); err != nil {
			t.Fatalf("grant share %s: %v", sh.Name, err)
		}
		var err error
		if _, shFiles[i+1], err = h.Store().Namespace().Create(t.Context(), anAdmin, entity.NewHandle(sh.ID, sh.Root), []byte("f0"), metadata.Regular(0o644)); err != nil {
			t.Fatalf("create a file in share %s: %v", sh.Name, err)
		}
	}
	caughtUp(t, h)
	for i, sh := range shares {
		file := shFiles[i]
		for chunk := range i + 1 {
			if err := writeSpared(t, h, sh.ID, file.ID, int64(chunk)*(1<<16), pattern(fmt.Sprint("w", i, chunk), 1<<16)); err != nil {
				t.Fatal(err)
			}
		}
	}

	scr := jscrape(t, h)
	dirty := scr["dittofs_journal_share_dirty_bytes"]
	var labeled, worstBytes int64
	var worst string
	var sum float64
	for labels, v := range dirty {
		share, ok := cutOne(labels, "share=")
		if !ok {
			t.Fatalf("row %q of share_dirty_bytes carries no share label", labels)
		}
		if share == "" {
			sum = v
			continue
		}
		labeled++
		if int64(v) > worstBytes {
			worstBytes, worst = int64(v), share
		}
	}
	if labeled != 20 {
		t.Errorf("share_dirty_bytes names %d shares, want the top 20 of 21", labeled)
	}
	if worst == "" {
		t.Fatal("share_dirty_bytes named no dirtiest share: every row was a sum row")
	}
	var every int64
	for i := range 21 {
		every += int64(i+1) << 16
	}
	if sum != float64(every) {
		t.Errorf("share_dirty_bytes sums every share's bytes to %v, want %d joined from %d named + the unlabelled row", sum, every, labeled)
	}
}

// A tag no attached share holds — a detached share's records — has no share
// label of its own and is counted in the unlabelled sum. The drive is the
// node's own removal walked to the shard's offload, where the binding is
// unbound while the journal still holds the tag's records: nothing has
// released or repacked them.
func TestJournalSeriesUnattachedTagCoversTheSum(t *testing.T) {
	t.Parallel()
	h, _ := seamed(t, 8<<20)
	configure(t, h, storeA)
	sh := createShare(t, h, "a", storeA)
	file := createFiles(t, h, sh, 1)[0]
	// The gate is taken before Start, as every test using it does: the hook
	// it writes races a runner turn otherwise.
	g := gateRunner(h)
	defer g.release()
	started(t, h)
	g.took(t)
	caughtUp(t, h)
	if err := writeSpared(t, h, sh.ID, file.ID, 0, pattern("detached", 128<<10)); err != nil {
		t.Fatal(err)
	}
	if err := jcommit(t, h, sh.ID, file.ID); err != nil {
		t.Fatal(err)
	}

	deleteShare(t, h, sh)
	g.offloaded(t, sh.ID)
	if _, bound := h.Node().Bound(sh.ID); bound {
		t.Fatal("the deleted share is still in the running set once its shard is offloaded, want its binding gone")
	}

	// Restart over the half-removed share: a start past the offload step
	// binds nothing, while the tag is not yet forgotten and its records are
	// still on disk - the detached share's records the collector must
	// count in the sum alone. The scrape runs once the filesystem step has
	// ended and before the runner starts, whose first turn forgets the tag.
	h.Restart(t)
	var scr map[string]map[string]float64
	h.Node().OnStep(func(step string) {
		if step == "filesystem" {
			scr = jscrape(t, h)
		}
	})
	started(t, h)
	if scr == nil {
		t.Fatal("the restart reached no filesystem step, so nothing was scraped")
	}
	used := scr["dittofs_journal_share_used_bytes"]
	labeled := 0
	var sum float64
	for labels, v := range used {
		share, ok := cutOne(labels, "share=")
		if !ok {
			t.Fatalf("row %q of share_used_bytes carries no share label", labels)
		}
		if share == "" {
			sum = v
			continue
		}
		labeled++
	}
	if labeled != 0 {
		t.Errorf("share_used_bytes names %d shares once the deleted share's only tag is detached, want none", labeled)
	}
	if sum <= 0 {
		t.Errorf("share_used_bytes sums to %v over the detached tag's written records, want them counted", sum)
	}
}

// A journal whose entry holds no open journal behind it — refused at Start,
// or closed since — exports no series: its zero snapshot would read as
// healthy, with the counters reset as the scrape shows them. The engine's
// own series stay, proving the scrape served.
func TestJournalSeriesClosedJournalAbsent(t *testing.T) {
	t.Parallel()
	noJournalSeries := func(scr map[string]map[string]float64) {
		t.Helper()
		for series := range scr {
			if !strings.HasPrefix(series, "dittofs_journal_") {
				continue
			}
			t.Errorf("a journal with no open journal behind its entry exported the series %s, want none", series)
		}
		if _, ok := scr["dittofs_engine_stability_points_total"]; !ok {
			t.Error("the engine's own series are missing from a scrape whose snapshot is fresh, want them served: only the journal's are absent")
		}
	}

	// The Start-refused shape: no journal ever opened.
	h, seam := seamed(t, 8<<20)
	if err := seam.Remove("format"); err != nil {
		t.Fatalf("take the device's format file away: %v", err)
	}
	startedUnready(t, h)
	noJournalSeries(jscrape(t, h))

	// The closed shape: a journal that served series, its engine since
	// closed, exports none — not the zeros its closed journal would answer
	// with as a reset, healthy-looking journal.
	h2, _ := seamed(t, 8<<20)
	startedUnready(t, h2)
	sh := addShare(t, h2)
	file := createFiles(t, h2, sh, 1)[0]
	caughtUp(t, h2)
	if err := writeSpared(t, h2, sh.ID, file.ID, 0, pattern("closed", 4096)); err != nil {
		t.Fatal(err)
	}
	if err := jcommit(t, h2, sh.ID, file.ID); err != nil {
		t.Fatal(err)
	}
	if scr := jscrape(t, h2); scr["dittofs_journal_written_bytes_total"] == nil {
		t.Fatal("the open journal exported no written_bytes series before the close, so the closed shape has nothing to lose")
	}
	if err := h2.Node().Engine().Close(t.Context()); err != nil {
		t.Fatalf("close the engine: %v", err)
	}
	noJournalSeries(jscrape(t, h2))
}

// Every journal series of a scrape uses only the allowed label names, the
// journal label is the journal's hex identity, never a device path, and no
// label value carries what RFC 25 §2.5's cardinality rule keeps private —
// a path, a slash.
func TestJournalSeriesLabelAllowList(t *testing.T) {
	t.Parallel()
	h, _ := seamedWith(t, 8<<20, nodetest.InMemory())
	started(t, h)
	sh := addShare(t, h)
	file := createFiles(t, h, sh, 1)[0]
	caughtUp(t, h)
	if err := writeSpared(t, h, sh.ID, file.ID, 0, pattern("labels", 4096)); err != nil {
		t.Fatal(err)
	}
	if err := jcommit(t, h, sh.ID, file.ID); err != nil {
		t.Fatal(err)
	}

	scr := jscrape(t, h)
	// le is the exposition format's own bucket label on a histogram's
	// _bucket rows, not a label the collector chose: it rides along.
	allowed := map[string]bool{"journal": true, "outcome": true, "kind": true, "share": true, "stream": true, "le": true}
	n := 0
	for series, vals := range scr {
		if !strings.HasPrefix(series, "dittofs_journal_") {
			continue
		}
		n++
		for labels := range vals {
			if !strings.HasSuffix(labels, ",") {
				t.Fatalf("row %q of %s is not the exposition's label shape", labels, series)
			}
			for pair := range splitLabels(labels) {
				k, v, _ := strings.Cut(pair, "=")
				if !allowed[k] {
					t.Errorf("series %s carries the label %q, outside the allow-list %v", series, k, allowed)
				}
				if k == "journal" {
					if len(v) != 32 || strings.TrimLeft(v, "0123456789abcdef") != "" {
						t.Errorf("series %s names the journal as %q, want hex of its 16-byte identity, never a path", series, v)
					}
				}
				if strings.Contains(v, "/") || strings.Contains(v, "\\") {
					t.Errorf("series %s carries the label value %q: a path has no place in an export", series, v)
				}
			}
		}
	}
	if n < 30 {
		t.Errorf("the scrape names %d journal series families over an open journal with a written share, want every series of the table", n)
	}
}

// A snapshot that does not answer within its deadline omits every series
// that reads it — the engine's included, its Stats is the wedge — counts
// one deadlined fetch in the partial counter, and leaks no goroutine per
// scrape: single flight keeps one wedged fetch for them all.
func TestSnapshotDeadlineOmitsAndCounts(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	started(t, h)
	// The status writer turns a status at once at Start and every second of
	// the node's clock after, and each turn reads the engine's conditions
	// through this same snapshot. The test waits for the first turn's write
	// before it injects: the next turn then waits on the clock, so the
	// flight the scrape leads is the only one the deadline sees.
	for range 500 {
		dated := false
		for s, err := range h.Store().Nodes().NodeStatuses(t.Context(), entity.NodeID{}) {
			if err == nil && s.Node == h.NodeID() {
				dated = true
				break
			}
		}
		if dated {
			break
		}
		// a bounded real-time poll of a real write
		<-time.After(10 * time.Millisecond)
	}
	dated := false
	for se, err := range h.Store().Nodes().NodeStatuses(t.Context(), entity.NodeID{}) {
		if err == nil && se.Node == h.NodeID() {
			dated = true
			break
		}
	}
	if !dated {
		t.Fatal("the status writer never wrote a first status within its 5 s poll, so the deadline has no clean baseline")
	}

	block := make(chan struct{})
	t.Cleanup(func() { close(block) }) // the wedged fetch answers whenever the test ends, success or not
	entered := make(chan struct{})
	var once sync.Once
	node.StatsThrough(h.Node(), func() engine.Stats {
		once.Do(func() { close(entered) })
		<-block
		return engine.Stats{}
	})

	type scrapeResult struct {
		out map[string]map[string]float64
		err error
	}
	done := make(chan scrapeResult, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- scrapeResult{err: fmt.Errorf("the scrape panicked: %v", r)}
			}
		}()
		out, err := jscrapeErr(t, h)
		done <- scrapeResult{out: out, err: err}
	}()
	select {
	case <-entered: // the flight is led, and its watcher armed from the clock's now
	case <-time.After(10 * time.Second):
		t.Fatal("the scrape never reached the snapshot")
	}
	// The deadline waits on the injected clock alone: no advance, no omit.
	h.Clock().Advance(6 * time.Second)
	var first scrapeResult
	select {
	case first = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the scrape never returned past its deadline")
	}
	if first.err != nil {
		t.Fatal(first.err)
	}
	for series := range first.out {
		if strings.HasPrefix(series, "dittofs_engine_") || strings.HasPrefix(series, "dittofs_journal_") {
			t.Errorf("the scrape served %s from a snapshot past its deadline, want the whole snapshot omitted", series)
		}
	}
	// Each omitting scrape counts once, per component — the engine's own
	// collector under component=engine, the journal's under component=journal
	// — because the counter is labelled by the component whose series an
	// export omitted, and each collector counts only its own. The wedge here
	// stays the one flight every scrape joins, so each component rises by
	// exactly one per omitting scrape; the registry gathers collectors in
	// parallel, so a scrape's own increment can land after the counter's
	// pass within that same scrape, and every reading is i or i+1.
	componentRow := func(scr map[string]map[string]float64, component string) (float64, bool) {
		v, ok := scr["dittofs_health_export_partial_total"]["component="+component+","]
		return v, ok
	}
	for i := 1; i <= 100; i++ {
		scr := jscrape(t, h)
		for _, component := range []string{"engine", "journal"} {
			v, ok := componentRow(scr, component)
			if !ok || (v != float64(i) && v != float64(i+1)) {
				t.Fatalf("the %s component of the partial counter read %v (present %v) at the %d-th scrape of the wedge, want exactly one count per omitting scrape (%d, or its own not yet landed, %d)", component, v, ok, i, i, i+1)
			}
		}
	}
	// One more scrape: the hundred and one before it have all landed, and
	// each own increment may have landed within its own exposition, so each
	// component reads 101 or 102. A double-counting collector reads twice
	// that; a stuck counter is caught by the loop's absolute readings above.
	scr := jscrape(t, h)
	for _, component := range []string{"engine", "journal"} {
		if v, _ := componentRow(scr, component); v != 101 && v != 102 {
			t.Errorf("the %s component of the partial counter = %v after 101 omitting scrapes and one more, want 101 (its own scrape's count may land within it, 102): every omitting scrape counts exactly once", component, v)
		}
	}

}

// pattern returns n distinct bytes: i modulo 251, offset by seed's hash, so
// no two seeds' patterns share a run.
func pattern(seed string, n int) []byte {
	var h uint64
	for _, c := range seed {
		h = h*131 + uint64(c)
	}
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(i%251) ^ byte(h)
	}
	return out
}

// indexOf is bytes.Index for []byte without the import's whole surface at
// the call sites.
func indexOf(b, p []byte) int {
	if len(p) == 0 {
		return 0
	}
	for i := 0; i+len(p) <= len(b); i++ {
		if b[i] == p[0] && string(b[i:i+len(p)]) == string(p) {
			return i
		}
	}
	return -1
}

// newestID is the highest segment id any file in the journal's directory
// names, segments and spares alike.
func newestID(t *testing.T, seam *kit.Seam) uint64 {
	t.Helper()
	names, err := seam.List()
	if err != nil {
		t.Fatal(err)
	}
	var newest uint64
	for _, name := range names {
		if !strings.HasSuffix(name, ".seg") && !strings.HasSuffix(name, ".spare.tmp") {
			continue
		}
		id, err := strconv.ParseUint(name[:strings.IndexByte(name, '.')], 10, 64)
		if err != nil {
			continue // not a name the journal gives a segment
		}
		newest = max(newest, id)
	}
	return newest
}

// flipPayloadByte inverts one byte of the first segment in the journal's
// directory that holds payload, through the seam, and syncs the file.
func flipPayloadByte(t *testing.T, seam *kit.Seam, payload []byte) {
	t.Helper()
	names, err := seam.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if !strings.HasSuffix(name, ".seg") {
			continue
		}
		f, err := seam.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		size, err := f.Size()
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, size)
		_, err = f.ReadAt(buf, 0)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		at := bytes.Index(buf, payload)
		if at >= 0 {
			if _, err := f.WriteAt([]byte{buf[at] ^ 0xff}, int64(at)); err != nil {
				t.Fatal(err)
			}
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if at >= 0 {
			return
		}
	}
	t.Fatal("the payload is in no segment of the journal's directory")
}

// plant writes a durable file under name in the journal's directory, through
// the seam, as a file someone copied in would be.
func plant(t *testing.T, seam *kit.Seam, name string, data []byte) error {
	t.Helper()
	f, err := seam.Create(name)
	if err != nil {
		return err
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		_ = f.Close()
		return err
	}
	return errors.Join(f.Sync(), f.Close(), seam.SyncDir())
}

// foreignSegment returns the other journal's segment that holds the given
// bytes, with its directory for the test to clean up. A segment the journal's
// records answer is the segment the reader of a foreign device would find;
// one of its empty or spare-shaped ones is dropped by the open without a
// rejection.
func foreignSegment(other *journaltest.Fixture, p []byte) ([]byte, string, error) {
	entries, err := os.ReadDir(other.Dir)
	if err != nil {
		return nil, "", err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".seg") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(other.Dir, e.Name()))
		if err != nil {
			return nil, "", err
		}
		if indexOf(b, p) >= 0 {
			return b, other.Dir, nil
		}
	}
	return nil, "", fmt.Errorf("no segment of %s holds the record", other.Dir)
}

// cutOne reads one label's value out of the joined label string the parsers
// build.
func cutOne(labels, name string) (string, bool) {
	i := strings.Index(labels, name)
	if i < 0 {
		return "", false
	}
	rest := labels[i+len(name):]
	if j := strings.IndexByte(rest, ','); j >= 0 {
		rest = rest[:j]
	}
	return rest, true
}

// splitLabels iterates the joined label string's pairs.
func splitLabels(labels string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, pair := range strings.Split(strings.TrimSuffix(labels, ","), ",") {
		if pair == "" {
			continue
		}
		out[pair] = struct{}{}
	}
	return out
}
