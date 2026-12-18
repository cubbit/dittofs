package reclaim_test

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type seqCallSite struct {
	file  string
	pos   token.Pos
	scope ast.Node
	args  []string
}

type domainLockCall struct {
	file    string
	pos     token.Pos
	scope   ast.Node
	arg     string
	release string
}

type unlockCall struct {
	pos   token.Pos
	scope ast.Node
}

// TestCopyDrawsItsSequenceNumbersUnderTheFileAppendDomain guards the
// structural invariant a copy draws its sequence number while the file's
// append domain is held: the forget barrier waits for that domain before it
// draws the forget record's sequence number, so a copy's number must never be
// drawn ahead of it. Every NextSeq reference in the package's non-test source
// is a direct call preceded by an unconditional c.dom.Lock on the stream's
// file in the same function scope with no early release before it, or in a
// function reached only through call sites that hold the domain for the
// argument they pass; copy.go's single call is in appendFile. The scan reads
// the literal c.dom.Lock shape, not an alias.
func TestCopyDrawsItsSequenceNumbersUnderTheFileAppendDomain(t *testing.T) {
	fset := token.NewFileSet()
	var (
		nextSeqCalls []seqCallSite
		nextSeqRefs  int
		lockCalls    = map[ast.Node][]domainLockCall{}
		unlockCalls  = map[ast.Node][]unlockCall{}
		streamFiles  = map[ast.Node][]string{}
		callSites    = map[string][]seqCallSite{}
		funcNames    = map[ast.Node]string{}
		render       = func(e ast.Expr) string {
			var b bytes.Buffer
			if err := printer.Fprint(&b, fset, e); err != nil {
				return ""
			}
			return b.String()
		}
	)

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
			scopeIndex := -1
			var scope ast.Node
			for i := len(stack) - 1; i >= 0; i-- {
				switch stack[i].(type) {
				case *ast.FuncDecl, *ast.FuncLit:
					scopeIndex = i
					scope = stack[i]
				}
				if scope != nil {
					break
				}
			}
			if fd, ok := n.(*ast.FuncDecl); ok && fd.Name != nil {
				funcNames[fd] = fd.Name.Name
			}
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "NextSeq" {
				nextSeqRefs++
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			conditional := false
			for i := scopeIndex + 1; i < len(stack)-1; i++ {
				switch stack[i].(type) {
				case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
					conditional = true
				}
			}
			parentIsDefer := len(stack) >= 2 && func() bool {
				_, ok := stack[len(stack)-2].(*ast.DeferStmt)
				return ok
			}()
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if sel.Sel.Name == "NextSeq" && scope != nil {
					nextSeqCalls = append(nextSeqCalls, seqCallSite{file: name, pos: call.Pos(), scope: scope})
				}
				if sel.Sel.Name == "Lock" {
					if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "dom" {
						if base, ok := inner.X.(*ast.Ident); ok && base.Name == "c" && !conditional && scope != nil && len(call.Args) == 1 {
							release := ""
							if len(stack) >= 2 {
								if assign, ok := stack[len(stack)-2].(*ast.AssignStmt); ok && len(assign.Lhs) == 1 {
									if id, ok := assign.Lhs[0].(*ast.Ident); ok {
										release = id.Name
									}
								}
							}
							lockCalls[scope] = append(lockCalls[scope], domainLockCall{
								file: name, pos: call.Pos(), scope: scope, arg: render(call.Args[0]), release: release,
							})
						}
					}
				}
				if sel.Sel.Name == "For" && scope != nil && len(call.Args) == 1 {
					if streams, ok := sel.X.(*ast.SelectorExpr); ok && streams.Sel.Name == "streams" {
						if base, ok := streams.X.(*ast.Ident); ok && base.Name == "c" {
							streamFiles[scope] = append(streamFiles[scope], render(call.Args[0]))
						}
					}
				}
			}
			if id, ok := call.Fun.(*ast.Ident); ok && !parentIsDefer && scope != nil {
				release := id.Name == "unlock"
				for _, l := range lockCalls[scope] {
					if l.release != "" && l.release == id.Name {
						release = true
					}
				}
				if release {
					unlockCalls[scope] = append(unlockCalls[scope], unlockCall{pos: call.Pos(), scope: scope})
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
				args := make([]string, 0, len(call.Args))
				for _, a := range call.Args {
					args = append(args, render(a))
				}
				callSites[callee] = append(callSites[callee], seqCallSite{file: name, pos: call.Pos(), scope: scope, args: args})
			}
			return true
		})
	}

	lockBefore := func(scope ast.Node, pos token.Pos) (domainLockCall, bool) {
		var best domainLockCall
		found := false
		for _, l := range lockCalls[scope] {
			if l.pos >= pos {
				continue
			}
			unlocked := false
			for _, u := range unlockCalls[scope] {
				if l.pos < u.pos && u.pos < pos {
					unlocked = true
					break
				}
			}
			if unlocked {
				continue
			}
			if !found || l.pos > best.pos {
				best, found = l, true
			}
		}
		return best, found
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
			if l, ok := lockBefore(s.scope, s.pos); ok {
				if !slices.Contains(s.args, l.arg) {
					return false
				}
				continue
			}
			if !calledOnlyLocked(s.scope, next) {
				return false
			}
		}
		return true
	}

	if nextSeqRefs != len(nextSeqCalls) {
		t.Errorf("the package references NextSeq %d times but calls it directly %d times: hold every draw to a direct call under the file append domain", nextSeqRefs, len(nextSeqCalls))
	}
	for _, s := range nextSeqCalls {
		if l, ok := lockBefore(s.scope, s.pos); ok {
			if !slices.Contains(streamFiles[s.scope], l.arg) {
				t.Errorf("%s: NextSeq at %v holds %q's domain, want the file its stream serves %v", s.file, fset.Position(s.pos), l.arg, streamFiles[s.scope])
			}
			continue
		}
		if calledOnlyLocked(s.scope, map[string]bool{}) {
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
