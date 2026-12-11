//go:build linux

package fuzz

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Trace writes both sides' results, one step per line.
func Trace(res *Result) string {
	var b strings.Builder
	for _, s := range res.Steps {
		mark := "  "
		if s.Diverge != nil {
			mark = "!!"
		}
		fmt.Fprintf(&b, "%s %s\n", mark, s.Line)
		fmt.Fprintf(&b, "     ref: %s\n", replySummary(s.Ref))
		fmt.Fprintf(&b, "     dut: %s\n", replySummary(s.Dut))
		for _, n := range s.Notes {
			fmt.Fprintf(&b, "     note: %s\n", n)
		}
		if s.Diverge != nil {
			fmt.Fprintf(&b, "     DIVERGES on %s: ref %s, dut %s\n", s.Diverge.Field, s.Diverge.Ref, s.Diverge.Dut)
		}
	}
	return b.String()
}

func replySummary(r Reply) string {
	if r.Fatal != "" {
		return "FATAL " + r.Fatal
	}
	s := errName(r.Errno)
	o := r.Out
	if o == nil {
		return s
	}
	switch {
	case o.Stat != nil:
		st := o.Stat
		s += fmt.Sprintf(" %s size=%d nlink=%d perm=%04o blocks=%d", st.Type, st.Size, st.Nlink, st.Perm, st.Blocks)
	case o.Dir != nil:
		s += " " + fmtDir(o.Dir)
	case o.Hash != "":
		s += fmt.Sprintf(" n=%d sha=%s", o.N, o.Hash)
	case o.Lock != nil:
		s += fmt.Sprintf(" lock=%+v", *o.Lock)
	case o.Names != nil:
		s += " " + strings.Join(o.Names, ",")
	case o.Bytes != nil:
		s += " " + short(o.Bytes)
	case o.N != 0:
		s += fmt.Sprintf(" n=%d", o.N)
	}
	return s
}

// Report is what a failing round leaves behind (DESIGN.md §11.4).
type Report struct {
	Round        uint64
	Gen          int
	Profile      string
	Auth         string
	Kernel       string
	Commit       string
	Stable       bool
	Sigs         []string
	MountOptions map[string]string
	Original     *Result
	Minimized    *Minimized
}

// SummaryLine is the report's first line, which an issue opened from it
// quotes (DESIGN.md §12.4): the round and the generator version name the
// plan, the commit fixes the comparator, the fixture and the DittoFS that
// gave the verdict, and the rest are the run's dimensions.
func (rp *Report) SummaryLine() string {
	line := fmt.Sprintf("round %d, gen %d, commit %s, profile %s, auth %s, kernel %s",
		rp.Round, rp.Gen, rp.Commit, rp.Profile, rp.Auth, rp.Kernel)
	if len(rp.MountOptions) > 0 {
		line += ", mount-options=" + FormatMountOptions(rp.MountOptions)
	}
	return line
}

// Write saves the report under dir/round-<N>/.
func (rp *Report) Write(dir string) (string, error) {
	d := filepath.Join(dir, fmt.Sprintf("round-%d", rp.Round))
	if err := os.MkdirAll(d, 0o755); err != nil {
		return "", err
	}
	var sum strings.Builder
	fmt.Fprintf(&sum, "%s\n", rp.SummaryLine())
	fmt.Fprintf(&sum, "signature: %s\n", rp.Original.Signature())
	if rp.Stable {
		fmt.Fprintf(&sum, "stable over %d runs\n", Replays)
	} else if len(rp.Sigs) > 0 {
		fmt.Fprintf(&sum, "UNSTABLE: %s\n", strings.Join(rp.Sigs, " | "))
	} else {
		fmt.Fprintf(&sum, "stability not checked (run interrupted)\n")
	}
	if rp.Original.DutLog != "" {
		fmt.Fprintf(&sum, "\nDittoFS was not running; log tail:\n%s\n", rp.Original.DutLog)
	}
	files := map[string]string{
		"original.plan":  rp.Original.Plan.Format(),
		"original.trace": Trace(rp.Original),
	}
	if m := rp.Minimized; m != nil {
		files["minimized.plan"] = m.Plan.Format()
		files["minimized.trace"] = Trace(m.Result)
		if m.Incomplete {
			fmt.Fprintf(&sum, "minimisation incomplete after %d runs (budget exhausted)\n", m.Runs)
		} else {
			fmt.Fprintf(&sum, "minimised to %d steps in %d runs\n", len(m.Plan.Steps), m.Runs)
		}
		if len(m.Leads) > 0 {
			fmt.Fprintf(&sum, "leads (other divergences met while minimising): %s\n", strings.Join(m.Leads, ", "))
		}
		proto := m.Plan.Proto
		if proto == "" {
			proto = "smb"
		}
		fmt.Fprintf(&sum, "\nreplay: fsfuzz run --proto %s --plan %s\n\n%s", proto, filepath.Join(d, "minimized.plan"), m.Plan.Format())
	} else {
		_ = os.Remove(filepath.Join(d, "minimized.plan"))
		_ = os.Remove(filepath.Join(d, "minimized.trace"))
	}
	files["summary.txt"] = sum.String()
	// Write summary last: a kill between renames must not leave a summary that
	// names a plan or trace the directory does not hold.
	summary := files["summary.txt"]
	delete(files, "summary.txt")
	for name, content := range files {
		// Write beside the target and rename, so a killed rewrite never leaves a
		// truncated plan or trace where a complete earlier write had succeeded.
		tmp := filepath.Join(d, "."+name+".tmp")
		if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, filepath.Join(d, name)); err != nil {
			return "", err
		}
	}
	tmp := filepath.Join(d, ".summary.txt.tmp")
	if err := os.WriteFile(tmp, []byte(summary), 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, filepath.Join(d, "summary.txt")); err != nil {
		return "", err
	}
	return d, nil
}
