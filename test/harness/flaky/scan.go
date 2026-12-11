// Package flaky finds the shapes of a Go test that make it pass and fail on
// the same code: a sleep standing in for an event, wall time as an
// assertion, a fixed port, process-wide state or counters. Each hit is a
// suspect to read, not a verdict.
package flaky

import (
	"cmp"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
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
//
// decision: a port that comes from a helper is not judged, since the scan
// cannot tell a helper that hands over a bound listener from one that returns
// a number to bind later; nor is a port with no host, as ":12049". Both are
// found by reading. Match them here if a reused port turns up in one.
var fixedAddr = regexp.MustCompile(`(127\.0\.0\.1|localhost|\[::1\]):[1-9]`)

// Scan parses one Go source file, named name for its errors, and returns its
// suspects in line order.
func Scan(name string, src []byte) ([]Hit, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	s := scanner{fset: fset, pkgs: map[string]string{}}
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
	// that hold an elapsed wall time, each in its own function.
	var fn *ast.FuncDecl
	held := func(n ast.Node, name string, value ast.Expr) {
		scope := ast.Node(f)
		if fn != nil && within(n, fn) {
			scope = fn
		}
		if s.elapsed(value) {
			s.since = append(s.since, named{name: name, scope: scope})
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		var body ast.Node
		switch n := n.(type) {
		case *ast.FuncDecl:
			fn = n
			s.decls = append(s.decls, n)
		case *ast.CallExpr:
			// What a cleanup runs puts state back.
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Cleanup" {
				for _, a := range n.Args {
					if fl, ok := a.(*ast.FuncLit); ok {
						s.cleanups = append(s.cleanups, fl)
					}
				}
			}
		case *ast.ForStmt:
			body = n
		case *ast.RangeStmt:
			body = n
		case *ast.FuncLit:
			s.funcs = append(s.funcs, n)
		case *ast.AssignStmt:
			for i, r := range n.Rhs {
				if id, ok := lhsIdent(n, i); ok {
					held(n, id, r)
				}
			}
		case *ast.ValueSpec:
			if len(n.Names) == len(n.Values) {
				for i, id := range n.Names {
					held(n, id.Name, n.Values[i])
				}
			}
		}
		if body != nil {
			s.loops = append(s.loops, loop{body: body, realTime: s.waitsOnRealTime(body)})
		}
		return true
	})
	ast.Inspect(f, s.visit)
	slices.SortStableFunc(s.hits, func(a, b Hit) int {
		return cmp.Or(a.Line-b.Line, strings.Compare(a.Scenario, b.Scenario), strings.Compare(a.Why, b.Why))
	})
	// Two calls of one shape and reason on one line, as a nested call, are one
	// suspect; the reason is a sort key so another hit between them does not part them.
	return slices.Compact(s.hits), nil
}

type loop struct {
	body     ast.Node // the whole loop, its condition and post statement in
	realTime bool     // the body sleeps, waits on a timer, or reads the wall time gone by or left
}

// named is a name and the function it is declared in, or the file.
type named struct {
	name  string
	scope ast.Node
}

type scanner struct {
	fset  *token.FileSet
	pkgs  map[string]string // an import's local name to its path
	since []named           // names assigned an elapsed wall time
	loops []loop
	funcs []*ast.FuncLit // a function literal ends the loop around it: a subtest is not a poll
	// the function literals given to a Cleanup, and the function declarations
	cleanups []*ast.FuncLit
	decls    []*ast.FuncDecl
	hits     []Hit
}

func (s *scanner) hit(n ast.Node, scenario, why string) {
	s.hits = append(s.hits, Hit{Line: s.fset.PositionFor(n.Pos(), false).Line, Scenario: scenario, Why: why})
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
			if p := s.pkgSel(l); (p == "os.Stdout" || p == "os.Stderr") && !s.inCleanup(n) {
				s.hit(n, "S9", p+" reassigned: inject an io.Writer")
			}
		}
	}
	return true
}

func (s *scanner) call(c *ast.CallExpr) {
	switch name := s.pkgCall(c); name {
	case "time.Sleep":
		// decision: a sleep in any loop is taken for the pause of a poll,
		// since the scan cannot tell a poll loop from a loop over cases; a
		// sleep then a check in a loop over cases is found by reading. Exempt
		// only a loop that reads the polled state if a flake turns up in one.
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
		// decision: a call that puts state back is not a suspect: one in a
		// Cleanup, or an Unsetenv of a name the same function gave to
		// t.Setenv, since testing.T has no Unsetenv and the pair is the way to
		// unset and still restore.
		if s.inCleanup(c) || name == "os.Unsetenv" && s.setByTest(c) {
			break
		}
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
		// decision: any method called Advance counts, since the scan reads no
		// types. A loop that waits on real time around some other Advance is a
		// suspect to dismiss. Match the receiver's type if such dismissals pile up.
		if f.Sel.Name == "Advance" && s.inLoop(c, true) {
			s.hit(c, "S20", "an injected clock advanced in a loop that also waits on real time: advance only when every loop is parked")
		}
		if f.Sel.Name == "After" || f.Sel.Name == "Before" {
			// In a loop it is the backstop of a poll.
			if s.readsNow(c) && !s.inLoop(c, false) {
				s.hit(c, "S11", "an expiry checked against the wall clock: inject the clock")
			}
		}
	}
}

// readsNow says whether the After or Before call c compares against time.Now.
func (s *scanner) readsNow(c *ast.CallExpr) bool {
	f, ok := c.Fun.(*ast.SelectorExpr)
	return ok && (s.pkgCall(f.X) == "time.Now" || len(c.Args) == 1 && s.pkgCall(c.Args[0]) == "time.Now")
}

// inLoop says whether n is in a loop of its own function; with realTime,
// only in a loop that also waits on real time.
func (s *scanner) inLoop(n ast.Node, realTime bool) bool {
	return slices.ContainsFunc(s.loops, func(l loop) bool {
		return within(n, l.body) && (l.realTime || !realTime) &&
			!slices.ContainsFunc(s.funcs, func(f *ast.FuncLit) bool { return within(f, l.body) && within(n, f) })
	})
}

// inCleanup says whether n is in a function literal given to a Cleanup.
func (s *scanner) inCleanup(n ast.Node) bool {
	return slices.ContainsFunc(s.cleanups, func(f *ast.FuncLit) bool { return within(n, f) })
}

// setByTest says whether the function around the os.Unsetenv call c also
// calls t.Setenv on the same name before it: the other order loses the
// variable's first value for the tests that follow. Only a receiver named like
// a parameter of type testing.T, B or TB of a function around c counts, and a
// function literal that does not hold c (a sibling subtest) is not read. The
// match is by name: a local that shadows the parameter with another type is
// not told apart, so its Setenv still exempts the Unsetenv (a missed hit).
func (s *scanner) setByTest(c *ast.CallExpr) bool {
	if len(c.Args) != 1 {
		return false
	}
	key := types.ExprString(c.Args[0])
	found := false
	for _, d := range s.decls {
		if !within(c, d) {
			continue
		}
		tests := map[string]bool{}
		ast.Inspect(d, func(n ast.Node) bool {
			var ft *ast.FuncType
			switch n := n.(type) {
			case *ast.FuncDecl:
				ft = n.Type
			case *ast.FuncLit:
				if !within(c, n) {
					return false
				}
				ft = n.Type
			}
			if ft != nil {
				for _, f := range ft.Params.List {
					if strings.Contains(types.ExprString(f.Type), "testing.") {
						for _, id := range f.Names {
							tests[id.Name] = true
						}
					}
				}
			}
			if call, ok := n.(*ast.CallExpr); ok && len(call.Args) > 0 {
				sel, ok := call.Fun.(*ast.SelectorExpr)
				recv, isID := ast.Expr(nil), false
				if ok {
					recv = sel.X
					_, isID = recv.(*ast.Ident)
				}
				if ok && isID && sel.Sel.Name == "Setenv" && tests[recv.(*ast.Ident).Name] &&
					types.ExprString(call.Args[0]) == key && call.Pos() < c.Pos() {
					found = true
				}
			}
			return !found
		})
	}
	return found
}

func within(n, outer ast.Node) bool { return outer.Pos() <= n.Pos() && n.End() <= outer.End() }

func (s *scanner) waitsOnRealTime(body ast.Node) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false // a function literal ends the loop, as in inLoop
		}
		c, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		switch s.pkgCall(c) {
		case "time.Sleep", "time.After", "time.NewTimer", "time.NewTicker":
			found = true
		}
		if s.elapsed(c) {
			found = true
		}
		if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
			if strings.HasPrefix(sel.Sel.Name, "Eventually") ||
				(sel.Sel.Name == "After" || sel.Sel.Name == "Before") && s.readsNow(c) {
				found = true // a deadline against the wall clock
			}
		}
		return !found
	})
	return found
}

// subSecond says whether a duration written as units, or a literal count of
// a unit, is under a second. A duration it cannot read is not, nor is zero:
// a context already expired on purpose.
//
// decision: only zero counts as expired on purpose, so a window of a few
// nanoseconds is still a suspect to read. Exempt it too if such windows turn
// out to be used only as expired contexts.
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
		switch {
		case !okx || !oky:
			return 0, false
		case e.Op == token.MUL:
			return x * y, true
		case e.Op == token.QUO && y != 0:
			return x / y, true
		}
		return 0, false
	}
	d, ok := units[s.pkgSel(e)]
	return d, ok
}

func (s *scanner) isSince(e ast.Expr) bool {
	if id, ok := e.(*ast.Ident); ok {
		return slices.ContainsFunc(s.since, func(v named) bool { return v.name == id.Name && within(id, v.scope) })
	}
	return s.elapsed(e)
}

// elapsed says whether e reads the wall time gone by or left: time.Since,
// time.Until or time.Now().Sub, or a method of one, as .Seconds().
func (s *scanner) elapsed(e ast.Node) bool {
	c, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	switch s.pkgCall(c) {
	case "time.Since", "time.Until":
		return true
	}
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if id, ok := sel.X.(*ast.Ident); ok {
		return s.isSince(id) // d.Milliseconds() of a d that holds time.Since
	}
	return sel.Sel.Name == "Sub" && s.pkgCall(sel.X) == "time.Now" || s.elapsed(sel.X)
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
