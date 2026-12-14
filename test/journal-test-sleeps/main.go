// Command journal-test-sleeps rejects a fixed wait in the journal's tests
// that stands in for an event.
//
// CLAUDE.md's "Writing tests" requires a test to synchronise on the event it
// waits for: a channel, a WaitGroup, the condition itself with a backstop, or
// the injected clock. A fixed wait standing in for an event is the sleep
// cause of a flake. A polling loop's pause is not a fixed wait, in either
// spelling, and neither is a select's backstop. The one exception is a
// bounded wait that is the assertion itself — a span over which a condition
// must stay false, driven by a worker no clock can reach — and its line says
// so.
//
// The check reads call expressions, so a time.Sleep named in a comment or a
// string is not a finding, and a renamed time import is. It exits 1 on any
// finding.
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const marker = "bounded wait is the assertion"

type finding struct {
	path string
	line int
}

func (f finding) String() string {
	return fmt.Sprintf("%s:%d: a fixed wait stands in for an event; wait on the event, or mark the line %q", f.path, f.line, marker)
}

func main() {
	roots := os.Args[1:]
	if len(roots) == 0 {
		roots = []string{"pkg/journal"}
	}
	findings, err := check(roots)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for _, f := range findings {
		fmt.Fprintln(os.Stderr, f)
	}
	if len(findings) > 0 {
		os.Exit(1)
	}
}

func check(roots []string) ([]finding, error) {
	var findings []finding
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fileFindings, err := checkFile(path)
			if err != nil {
				return err
			}
			findings = append(findings, fileFindings...)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return findings, nil
}

func checkFile(path string) ([]finding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	timeName, dot := "", false
	for _, imp := range file.Imports {
		if imp.Path.Value != `"time"` {
			continue
		}
		switch {
		case imp.Name == nil:
			timeName = "time"
		case imp.Name.Name == ".":
			dot = true
		case imp.Name.Name == "_":
		default:
			timeName = imp.Name.Name
		}
	}
	if timeName == "" && !dot {
		return nil, nil
	}

	marked := make(map[int]bool)
	for _, group := range file.Comments {
		for _, c := range group.List {
			start := fset.Position(c.Slash).Line
			for i, text := range strings.Split(c.Text, "\n") {
				if strings.Contains(strings.ToLower(text), marker) {
					marked[start+i] = true
				}
			}
		}
	}

	var findings []finding
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		stack = append(stack, n)
		switch n := n.(type) {
		case *ast.CallExpr:
			// A poll's pause is legal in either spelling; a fixed wait
			// anywhere else is what the rule refuses.
			if isSleep(n.Fun, timeName, dot) && !pollPause(stack) {
				findings = appendUnmarked(findings, marked, fset, path, n.Pos())
			}
		case *ast.UnaryExpr:
			// A receive on time.After is a fixed wait wherever it stands,
			// except as a poll's pause inside a loop or a select's backstop.
			if n.Op == token.ARROW && isTimeAfter(n.X, timeName, dot) && fixedWait(stack) {
				findings = appendUnmarked(findings, marked, fset, path, n.Pos())
			}
		}
		return true
	})
	return findings, nil
}

func appendUnmarked(findings []finding, marked map[int]bool, fset *token.FileSet, path string, pos token.Pos) []finding {
	line := fset.Position(pos).Line
	if !marked[line] {
		findings = append(findings, finding{path: path, line: line})
	}
	return findings
}

// pollPause reports whether the node at the top of stack is a polling loop's
// pause inside its own function: a for statement around it, before the
// function literal or declaration that encloses both.
//
// decision: a fixed-count loop is a poll by this test, though it may read no
// condition at all. Telling the two apart needs data flow, not syntax; a
// fixed wait hidden in a counting loop is a review matter, not a check one.
func pollPause(stack []ast.Node) bool {
	for i := len(stack) - 2; i >= 0; i-- {
		switch stack[i].(type) {
		case *ast.FuncLit, *ast.FuncDecl:
			return false
		case *ast.ForStmt, *ast.RangeStmt:
			return true
		}
	}
	return false
}

// fixedWait reports whether the receive at the top of stack stands on its
// own: a poll's pause has a for statement around it in the same function,
// and a select's backstop a comm clause of a select with another case.
//
// decision: a timer reached through a variable (ch := time.After(d); <-ch)
// is not followed. The check reads one expression, not data flow; a fixed
// wait hidden through a variable is a review matter, not a check one.
func fixedWait(stack []ast.Node) bool {
	if pollPause(stack) {
		return false
	}
	for i := len(stack) - 2; i >= 0; i-- {
		switch stack[i].(type) {
		case *ast.FuncLit, *ast.FuncDecl:
			return true
		case *ast.CommClause:
			if i >= 2 {
				if sel, ok := stack[i-2].(*ast.SelectStmt); ok && len(sel.Body.List) > 1 {
					return false
				}
			}
		}
	}
	return true
}

func isSleep(fun ast.Expr, timeName string, dot bool) bool {
	return isTimeFunc(fun, "Sleep", timeName, dot)
}

func isTimeAfter(fun ast.Expr, timeName string, dot bool) bool {
	call, ok := fun.(*ast.CallExpr)
	if ok && isTimeFunc(call.Fun, "After", timeName, dot) {
		return true
	}
	// time.NewTimer(d).C and time.NewTicker(d).C are the same fixed wait
	// behind a field, and time.Tick(d) the same wait behind a call.
	if sel, ok := fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "C" {
		if call, ok := sel.X.(*ast.CallExpr); ok {
			return isTimeFunc(call.Fun, "NewTimer", timeName, dot) ||
				isTimeFunc(call.Fun, "NewTicker", timeName, dot)
		}
	}
	if call, ok := fun.(*ast.CallExpr); ok {
		return isTimeFunc(call.Fun, "Tick", timeName, dot)
	}
	return false
}

func isTimeFunc(fun ast.Expr, name, timeName string, dot bool) bool {
	if id, ok := fun.(*ast.Ident); ok {
		return dot && id.Name == name
	}
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == timeName
}
