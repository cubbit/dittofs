//go:build linux

package fuzz

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// MinimiseBudget bounds a minimisation, so a slow divergence cannot consume the
// cell's timeout. The best plan found when it expires is still reported. It is
// a variable so a test can shorten it.
var MinimiseBudget = 5 * time.Minute

// Executor runs a plan once.
type Executor interface {
	Run(p *Plan) *Result
}

// Replays is how many times a failing round runs in all before it is called
// stable (DESIGN.md §11.1).
const Replays = 3

// Stability replays a failing plan and returns the signature of every run,
// the first one included.
func Stability(x Executor, first *Result) (bool, []string) {
	sigs := []string{first.Signature()}
	for i := 1; i < Replays; i++ {
		res := x.Run(first.Plan)
		if res.Err != nil {
			sigs = append(sigs, "error: "+res.Err.Error())
			continue
		}
		sigs = append(sigs, res.Signature())
	}
	for _, s := range sigs {
		if s != sigs[0] {
			return false, sigs
		}
	}
	return true, sigs
}

// Minimized is the result of shrinking a plan.
type Minimized struct {
	Plan       *Plan
	Result     *Result  // the last run of the minimised plan
	Leads      []string // other signatures met on the way
	Runs       int
	Incomplete bool // MinimiseBudget expired before a pass removed nothing
}

// Minimize shrinks a stable failing plan (DESIGN.md §11.2, §11.3): it removes
// one step at a time, from the last, keeping a removal when the replay still
// diverges with the same signature, until a pass removes nothing; then it
// tries each parameter at a simpler value under the same rule.
func Minimize(x Executor, failing *Result, log io.Writer) *Minimized {
	sig := failing.Signature()
	m := &Minimized{Plan: failing.Plan.Clone(), Result: failing}
	deadline := time.Now().Add(MinimiseBudget)
	leads := map[string]bool{}
	try := func(cand *Plan) bool {
		if time.Now().After(deadline) {
			m.Incomplete = true
			return false
		}
		m.Runs++
		res := x.Run(cand)
		got := res.Signature()
		if res.Err == nil && got == sig {
			m.Plan, m.Result = cand, res
			return true
		}
		if res.Err == nil && got != "" && !leads[got] {
			leads[got] = true
			m.Leads = append(m.Leads, got)
		}
		return false
	}
	for changed := true; changed && !m.Incomplete; {
		changed = false
		for i := len(m.Plan.Steps) - 1; i >= 0; i-- {
			if m.Incomplete || len(m.Plan.Steps) == 1 {
				break
			}
			cand := m.Plan.Clone()
			cand.Steps = append(cand.Steps[:i], cand.Steps[i+1:]...)
			if try(cand) {
				_, _ = fmt.Fprintf(log, "  minimise: removed step %d, %d left\n", i+1, len(m.Plan.Steps))
				changed = true
			}
		}
	}
	// The tree shrinks the same way: each object goes, with what is below it,
	// deepest first; then the wide directory empties and contents shorten.
	for i := len(m.Plan.Tree) - 1; i >= 0; i-- {
		if m.Incomplete {
			break
		}
		if i >= len(m.Plan.Tree) {
			continue
		}
		cand := m.Plan.Clone()
		gone := cand.Tree[i].Path
		cand.Tree = cand.Tree.Without(gone)
		if try(cand) {
			_, _ = fmt.Fprintf(log, "  minimise: removed tree object %s, %d left\n", gone, len(m.Plan.Tree))
		}
	}
	for i := range m.Plan.Tree {
		if m.Incomplete {
			break
		}
		if m.Plan.Tree[i].Fill > 0 {
			cand := m.Plan.Clone()
			cand.Tree[i].Fill = 0
			if try(cand) {
				_, _ = fmt.Fprintf(log, "  minimise: tree %s fill=0\n", cand.Tree[i].Path)
			}
		}
		if m.Plan.Tree[i].Dir {
			continue
		}
		if m.Plan.Tree[i].Off != "" {
			cand := m.Plan.Clone()
			cand.Tree[i].Off = ""
			if try(cand) {
				_, _ = fmt.Fprintf(log, "  minimise: tree %s off removed\n", cand.Tree[i].Path)
			}
		}
		for _, simpler := range simplerValues("tree", "len", m.Plan.Tree[i].Len) {
			cand := m.Plan.Clone()
			cand.Tree[i].Len = simpler
			if n, err := EvalSize(simpler); err == nil && n == 0 {
				cand.Tree[i].Off = ""
			}
			if try(cand) {
				_, _ = fmt.Fprintf(log, "  minimise: tree %s len=%s\n", cand.Tree[i].Path, simpler)
				break
			}
		}
	}
	for i := range m.Plan.Steps {
		if m.Incomplete {
			break
		}
		for _, k := range sortedKeys(m.Plan.Steps[i].Args) {
			for _, simpler := range simplerValues(m.Plan.Steps[i].Op, k, m.Plan.Steps[i].Args[k]) {
				cand := m.Plan.Clone()
				cand.Steps[i].Args[k] = simpler
				if try(cand) {
					_, _ = fmt.Fprintf(log, "  minimise: step %d %s=%s\n", i+1, k, simpler)
					break
				}
			}
		}
	}
	// Mount options shrink towards the fixed set: each drawn deviation goes,
	// one at a time, when the round diverges the same way without it. A
	// candidate that breaks a Needs rule is not a set the generator could
	// draw, so it is not tried.
	for changed := true; changed; {
		changed = false
		for _, cand := range mountOptionShrinks(m.Plan) {
			if try(cand) {
				_, _ = fmt.Fprintf(log, "  minimise: mount options %s\n", FormatMountOptions(m.Plan.MountOptions))
				changed = true
				break // rebuild the candidates from the plan that just shrank
			}
		}
		if len(m.Plan.MountOptions) == 0 {
			m.Plan.MountOptions = nil
		}
	}
	if m.Plan.Root != "open" {
		cand := m.Plan.Clone()
		cand.Root = "open"
		try(cand)
	}
	return m
}

// mountOptionShrinks returns the plans with one drawn option removed, in a
// fixed order, skipping a removal that breaks a Needs rule. A candidate is a
// set the generator could have drawn; the caller decides which one still
// diverges. The order makes the reported minimal set the same on every replay.
func mountOptionShrinks(p *Plan) []*Plan {
	pr, _ := ProtocolFor(p.Proto)
	var out []*Plan
	for _, k := range sortedKeys(p.MountOptions) {
		cand := p.Clone()
		delete(cand.MountOptions, k)
		if pr == nil || (pr.ValidMountOptions(cand.MountOptions) && stepsAllowed(pr, cand)) {
			out = append(out, cand)
		}
	}
	return out
}

// stepsAllowed reports whether every step of p is drawable under p's
// generator and option set.
func stepsAllowed(pr *Protocol, p *Plan) bool {
	if p.Root != "" && !pr.RootAllowed(p.Root, p.Gen, p.MountOptions) {
		return false
	}
	for _, s := range p.Steps {
		if !pr.StepAllowed(s.Op, p.Gen, p.MountOptions) {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// simplerValues returns candidates simpler than v, most simple first.
func simplerValues(op, key, v string) []string {
	var out []string
	add := func(c string) {
		if c != v {
			out = append(out, c)
		}
	}
	switch key {
	case "off", "off2", "len":
		// Drop one term of a sum, then try the smallest points.
		terms := SizeTerms(v)
		if len(terms) > 1 {
			for i := range terms {
				rest := append(append([]string(nil), terms[:i]...), terms[i+1:]...)
				c := JoinSizeTerms(rest)
				if n, err := EvalSize(c); err == nil && n >= 0 {
					add(c)
				}
			}
		}
		for _, p := range []string{"0", "1", "4096"} {
			if op == "getdents" && p == "0" {
				continue
			}
			add(p)
		}
	case "flags", "attrs", "how", "mode":
		if op == "open" || key == "attrs" || op == "fallocate" || op == "access" {
			parts := strings.Split(v, "|")
			for i := range parts {
				if op == "open" && i == 0 {
					continue // the access mode stays
				}
				rest := append(append([]string(nil), parts[:i]...), parts[i+1:]...)
				if len(rest) == 0 {
					if op == "access" {
						add("F_OK")
					} else {
						add("0")
					}
				} else {
					add(strings.Join(rest, "|"))
				}
			}
		}
	case "path", "path2":
		add("f0")
		add("d0")
	case "sd":
		out = append(out, simplerSDs(v)...)
	case "data":
		add("zero")
	}
	return out
}

// simplerSDs removes one ACE at a time, then the owner and group.
func simplerSDs(v string) []string {
	var out []string
	var aces [][2]int
	depth := 0
	start := 0
	for i, ch := range v {
		switch ch {
		case '(':
			if depth == 0 {
				start = i
			}
			depth++
		case ')':
			depth--
			if depth == 0 {
				aces = append(aces, [2]int{start, i + 1})
			}
		}
	}
	for i := len(aces) - 1; i >= 0; i-- {
		out = append(out, v[:aces[i][0]]+v[aces[i][1]:])
	}
	if strings.HasPrefix(v, "O:") {
		if i := strings.Index(v, "D:"); i > 0 {
			out = append(out, v[i:])
		}
	}
	return out
}
