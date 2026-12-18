package reclaim_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type seqCallSite struct {
	file  string
	pos   token.Pos
	scope ast.Node
}

// TestCopyDrawsItsSequenceNumbersUnderTheFileAppendDomain guards the
// structural invariant a copy draws its sequence number while the file's
// append domain is held: the forget barrier waits for that domain before it
// draws the forget record's sequence number, so a copy's number must never be
// drawn ahead of it. Every NextSeq call in the package's non-test source is
// either preceded by a dom.Lock in the same function scope or made only from
// call sites that hold one; copy.go's single call is in appendFile.
func TestCopyDrawsItsSequenceNumbersUnderTheFileAppendDomain(t *testing.T) {
	fset := token.NewFileSet()
	var nextSeqCalls []seqCallSite
	lockCalls := map[ast.Node][]token.Pos{}
	callSites := map[string][]seqCallSite{}
	funcNames := map[ast.Node]string{}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading the reclaim package directory: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(".", name)
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", path, err)
		}
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			var scope ast.Node
			for i := len(stack) - 1; i >= 0; i-- {
				switch stack[i].(type) {
				case *ast.FuncDecl, *ast.FuncLit:
					scope = stack[i]
				}
				if scope != nil {
					break
				}
			}
			if fd, ok := n.(*ast.FuncDecl); ok && fd.Name != nil {
				funcNames[fd] = fd.Name.Name
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if sel.Sel.Name == "NextSeq" {
					if scope == nil {
						t.Errorf("%s: NextSeq call outside a function", name)
						return true
					}
					nextSeqCalls = append(nextSeqCalls, seqCallSite{file: name, pos: call.Pos(), scope: scope})
				}
				if sel.Sel.Name == "Lock" {
					if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "dom" {
						if scope != nil {
							lockCalls[scope] = append(lockCalls[scope], call.Pos())
						}
					}
				}
			}
			callee := ""
			switch fn := call.Fun.(type) {
			case *ast.Ident:
				callee = fn.Name
			case *ast.SelectorExpr:
				callee = fn.Sel.Name
			}
			if callee != "" && scope != nil {
				callSites[callee] = append(callSites[callee], seqCallSite{file: name, pos: call.Pos(), scope: scope})
			}
			return true
		})
	}

	lockedBefore := func(scope ast.Node, pos token.Pos) bool {
		for _, p := range lockCalls[scope] {
			if p < pos {
				return true
			}
		}
		return false
	}
	var calledOnlyLocked func(scope ast.Node, seen map[string]bool) bool
	calledOnlyLocked = func(scope ast.Node, seen map[string]bool) bool {
		fd, ok := scope.(*ast.FuncDecl)
		if !ok {
			return false
		}
		name := funcNames[fd]
		sites := callSites[name]
		if len(sites) == 0 || seen[name] {
			return false
		}
		next := make(map[string]bool, len(seen)+1)
		for k, v := range seen {
			next[k] = v
		}
		next[name] = true
		for _, s := range sites {
			if lockedBefore(s.scope, s.pos) {
				continue
			}
			if !calledOnlyLocked(s.scope, next) {
				return false
			}
		}
		return true
	}

	for _, s := range nextSeqCalls {
		if lockedBefore(s.scope, s.pos) || calledOnlyLocked(s.scope, map[string]bool{}) {
			continue
		}
		t.Errorf("%s: NextSeq at %v is drawn outside the file append domain: take the file's domain before drawing the sequence number", s.file, fset.Position(s.pos))
	}

	var copyCalls int
	for _, s := range nextSeqCalls {
		if s.file != "copy.go" {
			continue
		}
		copyCalls++
		if fd, ok := s.scope.(*ast.FuncDecl); !ok || funcNames[fd] != "appendFile" {
			t.Errorf("copy.go: NextSeq at %v is not inside appendFile", fset.Position(s.pos))
		}
	}
	if copyCalls != 1 {
		t.Errorf("copy.go has %d NextSeq call sites, want 1 inside appendFile", copyCalls)
	}
}
