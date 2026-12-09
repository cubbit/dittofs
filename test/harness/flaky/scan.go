// Package flaky finds the shapes of a Go test that make it pass and fail on
// the same code: a sleep standing in for an event, wall time as an
// assertion, a fixed port, process-wide state or counters. Each hit is a
// suspect to read, not a verdict.
package flaky

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Hit is one suspect line: the scenario it looks like and why.
type Hit struct {
	Line     int
	Scenario string
	Why      string
}

// fixedAddr is a loopback address with a port other than 0, written into
// the test.
var fixedAddr = regexp.MustCompile(`(127\.0\.0\.1|localhost|\[::1\]):[1-9]`)

// Scan parses one Go source file, named name for its errors, and returns its
// suspects in line order.
func Scan(name string, src []byte) ([]Hit, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	s := scanner{fset: fset, pkgs: map[string]string{}, since: map[string]bool{}}
	for _, im := range f.Imports {
		p, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			continue
		}
		local := path.Base(p)
		if im.Name != nil {
			local = im.Name.Name
		}
		s.pkgs[local] = p
	}
	// First pass: the loops, whether each waits on real time, and the names
	// that hold a time.Since.
	ast.Inspect(f, func(n ast.Node) bool {
		var body ast.Node
		switch n := n.(type) {
		case *ast.ForStmt:
			body = n
		case *ast.RangeStmt:
			body = n
		case *ast.FuncLit:
			s.funcs = append(s.funcs, n)
		case *ast.AssignStmt:
			for i, r := range n.Rhs {
				if id, ok := lhsIdent(n, i); ok && s.pkgCall(r) == "time.Since" {
					s.since[id] = true
				}
			}
		}
		if body != nil {
			s.loops = append(s.loops, loop{body: body, realTime: s.waitsOnRealTime(body)})
		}
		return true
	})
	ast.Inspect(f, s.visit)
	slices.SortStableFunc(s.hits, func(a, b Hit) int { return a.Line - b.Line })
	// Two calls of one shape on one line, as a nested call, are one suspect.
	return slices.Compact(s.hits), nil
}

type loop struct {
	body     ast.Node // the whole loop, its condition and post statement in
	realTime bool     // the body sleeps, waits on a timer or polls with a deadline
}

type scanner struct {
	fset  *token.FileSet
	pkgs  map[string]string // an import's local name to its path
	since map[string]bool   // names assigned a time.Since
	loops []loop
	funcs []*ast.FuncLit // a function literal ends the loop around it: a subtest is not a poll
	hits  []Hit
}

func (s *scanner) hit(n ast.Node, scenario, why string) {
	s.hits = append(s.hits, Hit{Line: s.fset.Position(n.Pos()).Line, Scenario: scenario, Why: why})
}

func (s *scanner) visit(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.CallExpr:
		s.call(n)
	case *ast.BasicLit:
		if n.Kind == token.STRING && fixedAddr.MatchString(n.Value) {
			s.hit(n, "S8", "a fixed loopback port: listen on 127.0.0.1:0 and pass the listener on")
		}
	case *ast.BinaryExpr:
		switch n.Op {
		case token.LSS, token.LEQ, token.GTR, token.GEQ:
			// In a loop it is the deadline of a poll.
			if (s.isSince(n.X) || s.isSince(n.Y)) && !s.inLoop(n, false) {
				s.hit(n, "S2", "elapsed wall time compared to a bound: inject the clock, or make the bound a generous deadline")
			}
		}
	case *ast.AssignStmt:
		for _, l := range n.Lhs {
			if p := s.pkgSel(l); p == "os.Stdout" || p == "os.Stderr" {
				s.hit(n, "S9", p+" reassigned: inject an io.Writer")
			}
		}
	}
	return true
}

func (s *scanner) call(c *ast.CallExpr) {
	switch name := s.pkgCall(c); name {
	case "time.Sleep":
		if !s.inLoop(c, false) {
			s.hit(c, "S1", "a sleep, then the test goes on: wait on the event or poll the condition")
		}
	case "context.WithTimeout":
		if len(c.Args) > 0 && s.subSecond(c.Args[len(c.Args)-1]) {
			s.hit(c, "S3", name+" with a window under a second for real work: wait on the precondition, with one generous backstop")
		}
	case "runtime.Gosched":
		// In a loop it yields between polls; alone it hopes the other
		// goroutine runs first.
		if !s.inLoop(c, false) {
			s.hit(c, "S7", name+" to let another goroutine run first: park one side with a hook")
		}
	case "os.Setenv", "os.Unsetenv", "os.Chdir":
		s.hit(c, "S9", name+" changes the process for every test: use the testing.T method")
	case "runtime.ReadMemStats", "runtime.NumGoroutine":
		s.hit(c, "S19", name+" counts the whole process: use testing.AllocsPerRun, or find the goroutines by name")
	case "":
		s.method(c)
	}
}

// method checks a call that is not a package function: a method or a local
// function.
func (s *scanner) method(c *ast.CallExpr) {
	if f, ok := c.Fun.(*ast.SelectorExpr); ok {
		if f.Sel.Name == "Advance" && s.inLoop(c, true) {
			s.hit(c, "S20", "an injected clock advanced in a loop that also waits on real time: advance only when every loop is parked")
		}
		if f.Sel.Name == "After" || f.Sel.Name == "Before" {
			// In a loop it is the backstop of a poll.
			if s.pkgCall(f.X) == "time.Now" && !s.inLoop(c, false) {
				s.hit(c, "S11", "an expiry checked against the wall clock: inject the clock")
			}
		}
	}
}

// inLoop says whether n is in a loop of its own function; with realTime,
// only in a loop that also waits on real time.
func (s *scanner) inLoop(n ast.Node, realTime bool) bool {
	return slices.ContainsFunc(s.loops, func(l loop) bool {
		return within(n, l.body) && (l.realTime || !realTime) &&
			!slices.ContainsFunc(s.funcs, func(f *ast.FuncLit) bool { return within(f, l.body) && within(n, f) })
	})
}

func within(n, outer ast.Node) bool { return outer.Pos() <= n.Pos() && n.End() <= outer.End() }

func (s *scanner) waitsOnRealTime(body ast.Node) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		switch s.pkgCall(c) {
		case "time.Sleep", "time.After", "time.NewTimer", "time.NewTicker":
			found = true
		}
		if sel, ok := c.Fun.(*ast.SelectorExpr); ok && strings.HasPrefix(sel.Sel.Name, "Eventually") {
			found = true
		}
		return !found
	})
	return found
}

// subSecond says whether a duration written as units, or a literal count of
// a unit, is under a second. A duration it cannot read is not, nor is zero:
// a context already expired on purpose.
func (s *scanner) subSecond(e ast.Expr) bool {
	d, ok := s.duration(e)
	return ok && d > 0 && d < time.Second
}

var units = map[string]time.Duration{
	"time.Nanosecond": time.Nanosecond, "time.Microsecond": time.Microsecond,
	"time.Millisecond": time.Millisecond, "time.Second": time.Second,
	"time.Minute": time.Minute, "time.Hour": time.Hour,
}

func (s *scanner) duration(e ast.Expr) (time.Duration, bool) {
	switch e := e.(type) {
	case *ast.ParenExpr:
		return s.duration(e.X)
	case *ast.BasicLit:
		n, err := strconv.ParseInt(e.Value, 0, 64)
		return time.Duration(n), e.Kind == token.INT && err == nil
	case *ast.BinaryExpr:
		x, okx := s.duration(e.X)
		y, oky := s.duration(e.Y)
		return x * y, e.Op == token.MUL && okx && oky
	}
	d, ok := units[s.pkgSel(e)]
	return d, ok
}

func (s *scanner) isSince(e ast.Expr) bool {
	if id, ok := e.(*ast.Ident); ok {
		return s.since[id.Name]
	}
	return s.pkgCall(e) == "time.Since"
}

// pkgCall names a call of an imported package's function, as "time.Sleep",
// or returns "".
func (s *scanner) pkgCall(e ast.Node) string {
	c, ok := e.(*ast.CallExpr)
	if !ok {
		return ""
	}
	return s.pkgSel(c.Fun)
}

// pkgSel names a selector on an imported package, as "time.Millisecond", or
// returns "". A local name that shadows an import is taken for the import.
func (s *scanner) pkgSel(e ast.Node) string {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	x, ok := sel.X.(*ast.Ident)
	if !ok {
		return ""
	}
	p, ok := s.pkgs[x.Name]
	if !ok {
		return ""
	}
	return p + "." + sel.Sel.Name
}

func lhsIdent(a *ast.AssignStmt, i int) (string, bool) {
	if len(a.Lhs) != len(a.Rhs) {
		return "", false
	}
	id, ok := a.Lhs[i].(*ast.Ident)
	if !ok {
		return "", false
	}
	return id.Name, true
}
