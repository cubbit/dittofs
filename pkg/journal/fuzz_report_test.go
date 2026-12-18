package journal_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	fuzzStatsDirEnv = "DITTOFS_FUZZ_STATS_DIR"
	fuzzLogEnv      = "DITTOFS_FUZZ_LOG"
	fuzzReportEnv   = "DITTOFS_FUZZ_REPORT"
)

// openRefusalSignature is what an open refused at recovery prints in the
// fuzz log.
const openRefusalSignature = "open refused at recovery"

var (
	fuzzReachLineRE = regexp.MustCompile(`fuzz: elapsed: (\S+), (?:gathering baseline coverage|testing seed corpus): (\d+)/(\d+) completed(?:, now fuzzing with (\d+) workers)?`)
	fuzzExecsLineRE = regexp.MustCompile(`fuzz: elapsed: (\S+), execs: (\d+) \([^)]*/sec\)(?:, new interesting: \d+ \(total: (\d+)\))?`)
)

// journalFuzzStats accumulates one process's journal fuzz counter, which the
// fuzz worker writes beside the run's log for the cell's report. executedInputs
// counts inputs the target started; decodeDeaths counts inputs whose decoded
// program carried no step for the target to run.
type journalFuzzStats struct {
	executedInputs   atomic.Int64
	decodeDeaths     atomic.Int64
	restartCapHits   atomic.Int64
	quiesceBoundHits atomic.Int64
	ops              []atomic.Int64
}

func newJournalFuzzStats() *journalFuzzStats {
	return &journalFuzzStats{ops: make([]atomic.Int64, len(jops))}
}

type journalFuzzStatsSnapshot struct {
	ExecutedInputs   int64
	DecodeDeaths     int64
	RestartCapHits   int64
	QuiesceBoundHits int64
	Ops              map[string]int64
}

type journalFuzzStatsFile struct {
	PID              int              `json:"pid"`
	ExecutedInputs   int64            `json:"executed_inputs"`
	DecodeDeaths     int64            `json:"decode_deaths"`
	RestartCapHits   int64            `json:"restart_cap_hits"`
	QuiesceBoundHits int64            `json:"quiesce_bound_hits"`
	Ops              map[string]int64 `json:"ops"`
}

func (s *journalFuzzStats) snapshot() journalFuzzStatsSnapshot {
	snap := journalFuzzStatsSnapshot{
		ExecutedInputs:   s.executedInputs.Load(),
		DecodeDeaths:     s.decodeDeaths.Load(),
		RestartCapHits:   s.restartCapHits.Load(),
		QuiesceBoundHits: s.quiesceBoundHits.Load(),
		Ops:              make(map[string]int64, len(jops)),
	}
	for i, o := range jops {
		snap.Ops[o.name] = s.ops[i].Load()
	}
	return snap
}

func (s *journalFuzzStats) write(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	snap := s.snapshot()
	b, err := json.Marshal(journalFuzzStatsFile{
		PID:              os.Getpid(),
		ExecutedInputs:   snap.ExecutedInputs,
		DecodeDeaths:     snap.DecodeDeaths,
		RestartCapHits:   snap.RestartCapHits,
		QuiesceBoundHits: snap.QuiesceBoundHits,
		Ops:              snap.Ops,
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, fmt.Sprintf("stats-%d.json", os.Getpid())), append(b, '\n'), 0o644)
}

func loadJournalFuzzStats(dir string) (journalFuzzStatsSnapshot, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return journalFuzzStatsSnapshot{}, err
	}
	total := journalFuzzStatsSnapshot{Ops: make(map[string]int64, len(jops))}
	files := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return journalFuzzStatsSnapshot{}, err
		}
		var f journalFuzzStatsFile
		if err := json.Unmarshal(b, &f); err != nil {
			return journalFuzzStatsSnapshot{}, fmt.Errorf("%s: %w", e.Name(), err)
		}
		files++
		total.ExecutedInputs += f.ExecutedInputs
		total.DecodeDeaths += f.DecodeDeaths
		total.RestartCapHits += f.RestartCapHits
		total.QuiesceBoundHits += f.QuiesceBoundHits
		for name, n := range f.Ops {
			total.Ops[name] += n
		}
	}
	if files == 0 {
		return journalFuzzStatsSnapshot{}, fmt.Errorf("no fuzz statistics files in %s", dir)
	}
	return total, nil
}

type journalFuzzLog struct {
	EmptyCorpus     bool
	WarmupComplete  bool
	Workers         int
	Baseline        int
	CorpusTotal     int
	Execs           int64
	HaveExecs       bool
	Elapsed         time.Duration
	OpenRefusalHits int
}

func parseJournalFuzzLog(text string) (journalFuzzLog, error) {
	var out journalFuzzLog
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.Contains(line, "warning: starting with empty corpus") {
			out.EmptyCorpus = true
		}
		if m := fuzzReachLineRE.FindStringSubmatch(line); m != nil {
			if d, err := time.ParseDuration(m[1]); err == nil {
				out.Elapsed = max(out.Elapsed, d)
			} else {
				return out, err
			}
			done, err1 := strconv.Atoi(m[2])
			total, err2 := strconv.Atoi(m[3])
			if err1 != nil || err2 != nil {
				return out, fmt.Errorf("parsing baseline counts %q: %v %v", line, err1, err2)
			}
			out.Baseline = max(out.Baseline, total)
			if n := m[4]; n != "" {
				workers, err := strconv.Atoi(n)
				if err != nil {
					return out, err
				}
				out.Workers = workers
				if total > 0 && done >= total {
					out.WarmupComplete = true
				}
			}
		}
		if m := fuzzExecsLineRE.FindStringSubmatch(line); m != nil {
			d, err := time.ParseDuration(m[1])
			if err != nil {
				return out, err
			}
			out.Elapsed = max(out.Elapsed, d)
			n, err := strconv.ParseInt(m[2], 10, 64)
			if err != nil {
				return out, err
			}
			out.Execs = n
			out.HaveExecs = true
			if m[3] != "" {
				corpus, err := strconv.Atoi(m[3])
				if err != nil {
					return out, err
				}
				out.CorpusTotal = corpus
			}
		}
		out.OpenRefusalHits += strings.Count(line, openRefusalSignature)
	}
	return out, nil
}

type journalFuzzFloors struct {
	MinDuration time.Duration
	MinInputs   int64
	MinOpSteps  int64
}

// nightlyJournalFuzzFloors are the floors a five-minute fresh-corpus run
// clears with margin while a collapsed generator or a cut-short cell fails.
// decision: thousands of inputs and hundreds of the rarest operation are what
// the five-minute cell reaches; the floors sit well below that so a slower
// host still passes while an operation that stopped being drawn fails.
func nightlyJournalFuzzFloors() journalFuzzFloors {
	return journalFuzzFloors{
		MinDuration: 4*time.Minute + 30*time.Second,
		MinInputs:   500,
		MinOpSteps:  25,
	}
}

func checkJournalFuzzReport(s journalFuzzStatsSnapshot, l journalFuzzLog, f journalFuzzFloors) error {
	var problems []string
	if l.EmptyCorpus {
		problems = append(problems, "the fuzz run started with an empty corpus")
	}
	if !l.WarmupComplete {
		problems = append(problems, "the cell was cut short before baseline coverage completed")
	}
	if l.Baseline <= 0 {
		problems = append(problems, "the fuzz run had an empty corpus")
	}
	if !l.HaveExecs || l.Execs <= 0 {
		problems = append(problems, "the fuzz run executed no inputs")
	}
	if f.MinDuration > 0 && l.Elapsed < f.MinDuration {
		problems = append(problems, fmt.Sprintf("the cell was cut short: elapsed %s, want at least %s", l.Elapsed, f.MinDuration))
	}
	if s.ExecutedInputs < f.MinInputs {
		problems = append(problems, fmt.Sprintf("executed inputs %d, want at least %d", s.ExecutedInputs, f.MinInputs))
	}
	if l.OpenRefusalHits > 0 {
		problems = append(problems, fmt.Sprintf("open refusal occurred %d time(s)", l.OpenRefusalHits))
	}
	for _, o := range jops {
		if got := s.Ops[o.name]; got < f.MinOpSteps {
			problems = append(problems, fmt.Sprintf("operation %q ran %d times, want at least %d", o.name, got, f.MinOpSteps))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func formatJournalFuzzReport(s journalFuzzStatsSnapshot, l journalFuzzLog) string {
	var b strings.Builder
	fmt.Fprintf(&b, "journal fuzz report: inputs=%d execs=%d corpus=%d baseline=%d duration=%s workers=%d restart_cap_hits=%d quiesce_bound_hits=%d decode_deaths=%d open_refusal_signature=%d\n",
		s.ExecutedInputs, l.Execs, max(l.CorpusTotal, l.Baseline), l.Baseline, l.Elapsed, l.Workers,
		s.RestartCapHits, s.QuiesceBoundHits, s.DecodeDeaths, l.OpenRefusalHits)
	for _, o := range jops {
		fmt.Fprintf(&b, "  op %-22s %d\n", o.name, s.Ops[o.name])
	}
	return b.String()
}

func validJournalFuzzSnapshot() journalFuzzStatsSnapshot {
	snap := journalFuzzStatsSnapshot{ExecutedInputs: 1000, Ops: make(map[string]int64, len(jops))}
	for _, o := range jops {
		snap.Ops[o.name] = 100
	}
	return snap
}

func validJournalFuzzLog(f journalFuzzFloors) journalFuzzLog {
	return journalFuzzLog{
		WarmupComplete: true,
		Workers:        4,
		Baseline:       20,
		CorpusTotal:    25,
		Execs:          4000,
		HaveExecs:      true,
		Elapsed:        f.MinDuration + time.Minute,
	}
}

// TestJournalFuzzReportChecks holds the nightly report floors to their
// failures: a valid run passes, and a cut-short or empty run, an operation
// under its floor, or an open refusal fails naming the cause.
func TestJournalFuzzReportChecks(t *testing.T) {
	floors := nightlyJournalFuzzFloors()
	if err := checkJournalFuzzReport(validJournalFuzzSnapshot(), validJournalFuzzLog(floors), floors); err != nil {
		t.Fatalf("valid report: %v", err)
	}
	report := formatJournalFuzzReport(validJournalFuzzSnapshot(), validJournalFuzzLog(floors))
	for _, want := range []string{"inputs=1000", "execs=4000", "duration=", "restart_cap_hits=", "quiesce_bound_hits=", "decode_deaths=", "op write"} {
		if !strings.Contains(report, want) {
			t.Errorf("report does not contain %q:\n%s", want, report)
		}
	}

	cases := []struct {
		name   string
		mutate func(*journalFuzzStatsSnapshot, *journalFuzzLog)
		want   string
	}{
		{"empty corpus warning", func(_ *journalFuzzStatsSnapshot, l *journalFuzzLog) { l.EmptyCorpus = true }, "empty corpus"},
		{"baseline empty", func(_ *journalFuzzStatsSnapshot, l *journalFuzzLog) { l.WarmupComplete = true; l.Baseline = 0 }, "empty corpus"},
		{"warmup cut short", func(_ *journalFuzzStatsSnapshot, l *journalFuzzLog) { l.WarmupComplete = false }, "cut short"},
		{"no execs", func(_ *journalFuzzStatsSnapshot, l *journalFuzzLog) { l.HaveExecs = true; l.Execs = 0 }, "executed no inputs"},
		{"short duration", func(_ *journalFuzzStatsSnapshot, l *journalFuzzLog) { l.Elapsed = floors.MinDuration - time.Second }, "cut short"},
		{"few inputs", func(s *journalFuzzStatsSnapshot, _ *journalFuzzLog) { s.ExecutedInputs = floors.MinInputs - 1 }, "executed inputs"},
		{"op under floor", func(s *journalFuzzStatsSnapshot, _ *journalFuzzLog) { s.Ops["write"] = floors.MinOpSteps - 1 }, `operation "write" ran`},
		{"open refusal", func(_ *journalFuzzStatsSnapshot, l *journalFuzzLog) { l.OpenRefusalHits = 1 }, "open refusal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := validJournalFuzzSnapshot()
			l := validJournalFuzzLog(floors)
			tc.mutate(&s, &l)
			err := checkJournalFuzzReport(s, l, floors)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("check reported %v, want failure naming %q", err, tc.want)
			}
		})
	}
}

// TestJournalFuzzLogParsesReachAndSignature holds the log reader to the
// counters Go's fuzzer prints and the open refusal it counts.
func TestJournalFuzzLogParsesReachAndSignature(t *testing.T) {
	text := `warning: starting with empty corpus
fuzz: elapsed: 1s, gathering baseline coverage: 1/2 completed
fuzz: elapsed: 2s, gathering baseline coverage: 2/2 completed, now fuzzing with 4 workers
fuzz: elapsed: 3s, execs: 12 (6/sec), new interesting: 2 (total: 4)
fuzz: elapsed: 5m0s, execs: 1000 (3/sec), new interesting: 5 (total: 7)
the journal did not open again: fixture: open: journal: open refused at recovery: segment 12
`
	got, err := parseJournalFuzzLog(text)
	if err != nil {
		t.Fatal(err)
	}
	if !got.EmptyCorpus || !got.WarmupComplete || !got.HaveExecs {
		t.Fatalf("parsed flags empty=%v warmup=%v execs=%v, want all true", got.EmptyCorpus, got.WarmupComplete, got.HaveExecs)
	}
	if got.Workers != 4 || got.Baseline != 2 || got.CorpusTotal != 7 || got.Execs != 1000 || got.Elapsed != 5*time.Minute || got.OpenRefusalHits != 1 {
		t.Fatalf("parsed %+v, want workers 4 baseline 2 corpus 7 execs 1000 elapsed 5m signature 1", got)
	}

	clean, err := parseJournalFuzzLog("fuzz: elapsed: 2s, testing seed corpus: 3/3 completed, now fuzzing with 2 workers\n")
	if err != nil {
		t.Fatal(err)
	}
	if clean.EmptyCorpus || clean.OpenRefusalHits != 0 || !clean.WarmupComplete || clean.Baseline != 3 {
		t.Fatalf("parsed clean log %+v", clean)
	}
}

// TestJournalFuzzStatsFiles holds the statistics files to their sum and their
// empty-directory refusal.
func TestJournalFuzzStatsFiles(t *testing.T) {
	if _, err := loadJournalFuzzStats(t.TempDir()); err == nil {
		t.Fatal("loading an empty statistics directory succeeded")
	}

	dir := t.TempDir()
	for i, f := range []journalFuzzStatsFile{
		{PID: 1, ExecutedInputs: 10, DecodeDeaths: 1, RestartCapHits: 2, QuiesceBoundHits: 3, Ops: map[string]int64{"write": 4, "read": 5}},
		{PID: 2, ExecutedInputs: 20, DecodeDeaths: 4, RestartCapHits: 5, QuiesceBoundHits: 6, Ops: map[string]int64{"write": 7, "read": 8}},
	} {
		b, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("stats-%d.json", i)), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := loadJournalFuzzStats(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.ExecutedInputs != 30 || got.DecodeDeaths != 5 || got.RestartCapHits != 7 || got.QuiesceBoundHits != 9 || got.Ops["write"] != 11 || got.Ops["read"] != 13 {
		t.Fatalf("aggregated %+v, want inputs 30 deaths 5 cap 7 quiesce 9 write 11 read 13", got)
	}

	statsDir := t.TempDir()
	s := newJournalFuzzStats()
	s.executedInputs.Store(7)
	s.ops[0].Store(3)
	if err := s.write(statsDir); err != nil {
		t.Fatal(err)
	}
	written, err := loadJournalFuzzStats(statsDir)
	if err != nil {
		t.Fatal(err)
	}
	if written.ExecutedInputs != 7 || written.Ops[jops[0].name] != 3 {
		t.Fatalf("written stats loaded %+v, want inputs 7 and %s 3", written, jops[0].name)
	}
}

// TestJournalFuzzReport checks the nightly fuzz cell's own statistics and log
// when the cell supplies them; the pure checks above cover the same rules in
// unit runs.
func TestJournalFuzzReport(t *testing.T) {
	statsDir := os.Getenv(fuzzStatsDirEnv)
	logPath := os.Getenv(fuzzLogEnv)
	if statsDir == "" && logPath == "" {
		// decision: the fuzz cell sets the statistics and log paths; unit runs check the parser and floors on synthetic runs.
		t.Skip("fuzz cell artifacts not supplied")
	}
	if statsDir == "" || logPath == "" {
		t.Fatalf("both %s and %s must be set", fuzzStatsDirEnv, fuzzLogEnv)
	}
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logReport, err := parseJournalFuzzLog(string(b))
	if err != nil {
		t.Fatal(err)
	}
	summary, err := loadJournalFuzzStats(statsDir)
	if err != nil {
		t.Fatal(err)
	}
	report := formatJournalFuzzReport(summary, logReport)
	if path := os.Getenv(fuzzReportEnv); path != "" {
		if err := os.WriteFile(path, []byte(report), 0o644); err != nil {
			t.Errorf("writing the fuzz report: %v", err)
		}
	}
	t.Log("\n" + report)
	if err := checkJournalFuzzReport(summary, logReport, nightlyJournalFuzzFloors()); err != nil {
		t.Fatal(err)
	}
}
