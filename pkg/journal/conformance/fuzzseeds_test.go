//go:build journal_conformance

package conformance

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// The domains of the FuzzJournal parameters a corpus value is moved onto: the
// nearest member, the lower one on a tie. Offsets and lengths are carried
// exactly, the domains holding every one the corpora use.
var (
	seedPicks   = []int64{0, 1, 2, 3, 7, 31, 63, 127, 128, 255}
	seedBytes   = []int64{1, 8, 64, 1024}
	seedSeeds   = []int64{1, 2, 3, 7, 11, 127}
	seedNameFor = map[model.Op]string{
		model.OpWrite: "write", model.OpRead: "read", model.OpSync: "sync", model.OpFill: "fill",
		model.OpStaleFill: "stale_fill", model.OpTruncate: "truncate", model.OpDeallocate: "deallocate",
		model.OpDelete: "delete", model.OpSettle: "settle", model.OpRepack: "repack",
		model.OpForget: "forget", model.OpReopen: "reopen",
	}
)

func snap(v int64, domain []int64) int64 {
	best := domain[0]
	for _, d := range domain[1:] {
		if abs(d-v) < abs(best-v) {
			best = d
		}
	}

	return best
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}

	return v
}

// corpusToSeed renders steps as a FuzzJournal seed text. Every offset, length,
// pick, torn byte count and reorder seed is snapped to its domain; a step the
// op table has no op for is refused.
func corpusToSeed(steps []model.Step) (string, error) {
	var lines []string
	for i, s := range steps {
		at := fmt.Sprintf("share=%d, file=%d", s.Share, s.File)
		off, ln, pick := s.Off, s.Len, snap(int64(s.Pick), seedPicks)
		// decision: an offset in the far window (a region measured back from the
		// largest offset, whose start moves with the step's length) has no
		// static domain value; it becomes 16384. What this approximates is the
		// EOF-relative moves, and the real far windows stay covered by the
		// conformance tests that run the classic corpus.
		if off > 1<<40 {
			off = 16384
		}
		var l string
		switch s.Op {
		case model.OpWrite:
			l = fmt.Sprintf("write(%s, off=%d, len=%d, pattern=0x%02x)", at, off, ln, s.Byte)
		case model.OpRead:
			l = fmt.Sprintf("read(%s, off=%d, len=%d)", at, off, ln)
		case model.OpSync, model.OpDelete:
			l = fmt.Sprintf("%s(%s)", seedNameFor[s.Op], at)
		case model.OpFill, model.OpStaleFill:
			l = fmt.Sprintf("%s(%s, off=%d, len=%d, pick=%d, pattern=0x%02x)", seedNameFor[s.Op], at, off, ln, pick, s.Byte)
		case model.OpTruncate:
			l = fmt.Sprintf("truncate(%s, off=%d)", at, off)
		case model.OpDeallocate:
			l = fmt.Sprintf("deallocate(%s, off=%d, len=%d)", at, off, ln)
		case model.OpSettle:
			l = fmt.Sprintf("settle(%s, pick=%d)", at, pick)
		case model.OpRepack, model.OpReopen:
			l = seedNameFor[s.Op] + "()"
		case model.OpForget:
			l = fmt.Sprintf("forget(share=%d)", s.Share)
		case model.OpCrash:
			kind := model.CrashKind(s.Pick % 3)
			arg := int64(s.Off)
			switch kind {
			case model.CrashLost:
				l = "crash()"
			case model.CrashTorn:
				l = fmt.Sprintf("crash_torn(bytes=%d)", snap(arg, seedBytes))
			default:
				l = fmt.Sprintf("crash_reordered(seed=%d)", snap(arg, seedSeeds))
			}
		default:
			return "", fmt.Errorf("step %d: %v has no op in the FuzzJournal table", i, s.Op)
		}
		lines = append(lines, l)
	}

	return strings.Join(lines, "\n"), nil
}

// converted is one corpus file of a retiring target, with the classic run of
// that target.
type converted struct {
	name    string
	crasher bool
	steps   []model.Step
	classic func(t *testing.T, c converted)
}

func retiringCorpora(t *testing.T) []converted {
	t.Helper()

	dataPath := func(t *testing.T, c converted) {
		open, _ := journaltest.DataPathTargets(t)
		model.CheckDataPath(t, c.name, c.steps, open, "classic data-path run")
	}
	var out []converted
	seqs, err := model.ReadCorpus("testdata/model-datapath")
	if err != nil {
		t.Fatalf("read the data-path corpus: %v", err)
	}
	for _, s := range seqs {
		out = append(out, converted{name: "datapath-" + strings.TrimSuffix(s.Name, ".txt"), steps: s.Steps, classic: dataPath})
	}

	// The binary crashers are FuzzModelRepack's: decoded over RepackOps, every
	// crash landed on the losing kind, run as CheckDataPath as that target did.
	dir := "testdata/fuzz/FuzzModelRepack"
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		// "go test fuzz v1\n[]byte("...")\n"
		lit := strings.TrimSuffix(strings.SplitN(string(raw), "\n", 2)[1], "\n")
		lit = strings.TrimSuffix(strings.TrimPrefix(lit, "[]byte("), ")")
		data, err := unquoteGo(lit)
		if err != nil {
			t.Fatalf("%s: %v", f.Name(), err)
		}
		steps := losingCrashes(decodeSteps(data, model.RepackOps))
		out = append(out, converted{name: f.Name(), crasher: true, steps: steps, classic: func(t *testing.T, c converted) {
			open, _ := journaltest.DataPathTargets(t)
			model.CheckDataPath(t, c.name, c.steps, open, "classic repack run, data-path views")
			openIdx, _ := journaltest.ModelTargets(t)
			model.Check(t, c.name, c.steps, openIdx, "classic repack run, indexed views")
		}})
	}

	return out
}

// TestConvertedCorpusMatches runs every retiring corpus file through its
// classic path, after checking it converts.
func TestConvertedCorpusMatches(t *testing.T) {
	for _, c := range retiringCorpora(t) {
		t.Run(c.name, func(t *testing.T) {
			if _, err := corpusToSeed(c.steps); err != nil {
				t.Fatal(err)
			}
			c.classic(t, c)
		})
	}
}

// TestDumpConvertedSeeds writes the converted seed texts to the file named by
// DITTOFS_FUZZ_CONVERT_OUT, a crasher's heading marked; without it the texts go to a temp file.
func TestDumpConvertedSeeds(t *testing.T) {
	path := os.Getenv("DITTOFS_FUZZ_CONVERT_OUT")
	if path == "" {
		path = filepath.Join(t.TempDir(), "seeds.txt") // no file asked for: convert and discard
	}
	var b strings.Builder
	for _, c := range retiringCorpora(t) {
		text, err := corpusToSeed(c.steps)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		kind := "corpus"
		if c.crasher {
			kind = "crasher"
		}
		fmt.Fprintf(&b, "## %s %s (%d steps)\n%s\n\n", kind, c.name, len(c.steps), text)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func unquoteGo(lit string) ([]byte, error) {
	s, err := strconv.Unquote(lit)
	return []byte(s), err
}
