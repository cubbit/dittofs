package vfstest_test

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// backstop bounds every wait on an event, so a test that would hang fails.
const backstop = 10 * time.Second

var errFault = errors.New("armed fault")

// ops is every Service method's Op.
func ops() []vfs.Op {
	var all []vfs.Op
	for op := vfs.Op(1); op.String() != "Op(?)"; op++ {
		all = append(all, op)
	}
	return all
}

// call calls s's method of op with zero arguments, but one reference in each
// list, and answers its errors, nil included.
func call(ctx context.Context, s vfs.Service, op vfs.Op) []error {
	m := reflect.ValueOf(s).MethodByName(op.String())
	args := []reflect.Value{reflect.ValueOf(ctx)}
	for j := 1; j < m.Type().NumIn(); j++ {
		in := m.Type().In(j)
		a := reflect.Zero(in)
		if in.Kind() == reflect.Slice && in.Elem().Kind() == reflect.Struct {
			a = reflect.MakeSlice(in, 1, 1)
		}
		args = append(args, a)
	}
	var errs []error
	for _, r := range m.Call(args) {
		switch e := r.Interface().(type) {
		case []error:
			errs = append(errs, e...)
		default:
			if r.Type() == reflect.TypeFor[error]() {
				err, _ := e.(error)
				errs = append(errs, err)
			}
		}
	}
	return errs
}

// failed reports whether a call answered errFault.
func failed(errs []error) bool {
	for _, err := range errs {
		if errors.Is(err, errFault) {
			return true
		}
	}
	return false
}

// reached reports whether h's call has arrived.
func reached(h *vfstest.Hold) bool {
	select {
	case <-h.Reached():
		return true
	default:
		return false
	}
}

// Every Service method of FaultService consults its own Op first and then
// returns inner's same method's results, its arguments passed in order and
// unchanged: read from the source, since a swapped argument changes nothing
// a test over a service answering zero values can see.
func TestFaultsWrapsEveryMethodAsWritten(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "faults.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	decls := map[string]*ast.FuncDecl{}
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if ok && fn.Recv != nil && types.ExprString(fn.Recv.List[0].Type) == "*FaultService" {
			decls[fn.Name.Name] = fn
		}
	}
	it := reflect.TypeFor[vfs.Service]()
	for i := range it.NumMethod() {
		name := it.Method(i).Name
		fn := decls[name]
		if fn == nil {
			t.Errorf("%s: no method of *FaultService in faults.go", name)
			continue
		}
		var params []string
		for _, p := range fn.Type.Params.List {
			for _, n := range p.Names {
				params = append(params, n.Name)
			}
		}
		// Renew takes its own fault instead of consulting at, because a
		// scripted answer hands the call a status in inner's place, and at
		// answers errors only. Its body is one statement longer for the same
		// reason (assignment, switch, return); every other method keeps the
		// two-statement wrap.
		want := "f.at(ctx, vfs.Op" + name + ")"
		size := 2

		if name == "Renew" {
			want = "f.take(vfs.OpRenew)"
			size = 3
		}

		// ClientByName takes its own fault for the same reason: assignment,
		// two ifs, return.
		if name == "ClientByName" {
			want = "f.take(vfs.OpClientByName)"
			size = 4
		}

		body := fn.Body.List
		var consult, pass string
		if s, ok := body[0].(*ast.IfStmt); ok && s.Init != nil {
			if a, ok := s.Init.(*ast.AssignStmt); ok && len(a.Rhs) == 1 {
				consult = types.ExprString(a.Rhs[0])
			}
		}

		if a, ok := body[0].(*ast.AssignStmt); ok && len(a.Rhs) == 1 {
			consult = types.ExprString(a.Rhs[0])
		}

		if r, ok := body[len(body)-1].(*ast.ReturnStmt); ok && len(r.Results) == 1 {
			pass = types.ExprString(r.Results[0])
		}
		if e, ok := body[len(body)-1].(*ast.ExprStmt); ok && fn.Type.Results == nil {
			pass = types.ExprString(e.X)
		}

		if len(body) != size || consult != want {
			t.Errorf(
				"%s first consults %q, want %q, over a body of %d statements, want %d",
				name, consult, want, len(body), size,
			)
		}
		if want := "f.inner." + name + "(" + strings.Join(params, ", ") + ")"; pass != want {
			t.Errorf("%s ends in %q, want %q", name, pass, want)
		}
	}
}

// A fault armed on one method fires on that method's next call alone: every
// other method's call passes through to inner, the faulted call answers the
// fault, where its method answers an error, without reaching inner, and the
// call after it passes through again.
func TestFailFiresOnItsMethodAlone(t *testing.T) {
	ctx := t.Context()
	for _, op := range ops() {
		inner := vfstest.Faults(vfstest.Null{})
		reach := inner.Hold(op) // released at once: it only shows whether inner was reached
		reach.Release()
		s := vfstest.Faults(inner)
		s.Fail(op, errFault)
		for _, other := range ops() {
			if other != op && failed(call(ctx, s, other)) {
				t.Errorf("%v answered the fault armed on %v", other, op)
			}
		}
		if errs := call(ctx, s, op); len(errs) > 0 && !failed(errs) {
			t.Errorf("%v did not answer the fault armed on it", op)
		}
		if reached(reach) {
			t.Errorf("%v reached inner, though its fault answered it", op)
		}
		if failed(call(ctx, s, op)) {
			t.Errorf("%v answered its fault a second time", op)
		}
		if !reached(reach) {
			t.Errorf("%v did not reach inner once its fault had fired", op)
		}
	}
}

// Faults armed on one method fire one call each, the one armed first on the
// next call, and the call after them all passes through.
func TestFailsOnOneMethodFireInArmingOrder(t *testing.T) {
	errSecond := errors.New("second fault")
	s := vfstest.Faults(vfstest.Null{})
	s.Fail(vfs.OpWrite, errFault)
	s.Fail(vfs.OpWrite, errSecond)
	for i, want := range []error{errFault, errSecond, nil} {
		if _, got := s.Write(t.Context(), vfs.Call{}, vfs.OpenRef{}, 0, nil, vfs.Unstable); got != want {
			t.Errorf("Write %d: got %v, want %v", i+1, got, want)
		}
	}
}

// Disarm answers each fault not yet fired, in the order armed, and leaves
// none: the calls after it pass through.
func TestDisarmAnswersAndRemovesEveryUnfiredFault(t *testing.T) {
	s := vfstest.Faults(vfstest.Null{})
	s.Fail(vfs.OpWrite, errFault)
	s.Hold(vfs.OpSetAttr)
	s.Fail(vfs.OpUnlink, errFault)
	if _, err := s.Unlink(t.Context(), vfs.Call{}, vfs.Target{}, nil); err != errFault {
		t.Fatalf("Unlink: got %v, want the fault", err)
	}
	if got, want := s.Disarm(), []vfs.Op{vfs.OpWrite, vfs.OpSetAttr}; !reflect.DeepEqual(got, want) {
		t.Errorf("Disarm: got %v, want %v", got, want)
	}
	if _, err := s.Write(t.Context(), vfs.Call{}, vfs.OpenRef{}, 0, nil, vfs.Unstable); err != nil {
		t.Errorf("Write after Disarm: got %v, want it passed through", err)
	}
	if got := s.Disarm(); len(got) != 0 {
		t.Errorf("a second Disarm: got %v, want none", got)
	}
}

// A fault on TestState answers its error for every reference, one each.
func TestFailOnTestStateAnswersEveryReference(t *testing.T) {
	s := vfstest.Faults(vfstest.Null{})
	s.Fail(vfs.OpTestState, errFault)
	errs := s.TestState(t.Context(), vfs.Call{}, 0, make([]vfs.StateRef, 2))
	if len(errs) != 2 {
		t.Fatalf("TestState of two references answered %d errors, want 2", len(errs))
	}
	for i, err := range errs {
		if err != errFault {
			t.Errorf("TestState reference %d: got %v, want %v", i, err, errFault)
		}
	}
}

// A held call waits until the test releases it and returns only after the
// release, while other calls pass meanwhile; it then passes through to inner.
func TestHoldKeepsTheCallUntilReleased(t *testing.T) {
	ctx := t.Context()
	inner := vfstest.Faults(vfstest.Null{})
	reach := inner.Hold(vfs.OpWrite)
	reach.Release()
	s := vfstest.Faults(inner)
	h := s.Hold(vfs.OpWrite)

	var released atomic.Bool
	early := make(chan bool, 1)
	go func() {
		_, _ = s.Write(ctx, vfs.Call{}, vfs.OpenRef{}, 0, []byte("x"), vfs.Unstable)
		early <- !released.Load()
	}()
	select {
	case <-h.Reached():
	case <-time.After(backstop):
		t.Fatal("the held Write never arrived")
	}
	other := make(chan error, 1)
	go func() {
		_, err := s.GetAttr(ctx, vfs.Call{}, nil)
		other <- err
	}()
	select {
	case err := <-other:
		if err != nil {
			t.Fatalf("GetAttr while a Write is held: %v", err)
		}
	case <-time.After(backstop):
		t.Fatal("GetAttr did not return while a Write was held")
	}
	select {
	case <-early:
		t.Fatal("the held Write returned before the release")
	default:
	}
	if reached(reach) {
		t.Fatal("the held Write reached inner before the release")
	}
	released.Store(true)
	h.Release()
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("a second Release panicked: %v, want it to do nothing", r)
			}
		}()
		h.Release()
	}()
	select {
	case e := <-early:
		if e {
			t.Error("the held Write returned before the release")
		}
	case <-time.After(backstop):
		t.Fatal("the released Write never returned")
	}
	if !reached(reach) {
		t.Error("the released Write did not reach inner")
	}
}

// A held call whose context ends stops waiting and passes through to inner,
// with no release.
func TestHoldEndsWithTheCallsContext(t *testing.T) {
	inner := vfstest.Faults(vfstest.Null{})
	reach := inner.Hold(vfs.OpCreate)
	reach.Release()
	s := vfstest.Faults(inner)
	h := s.Hold(vfs.OpCreate)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		_, _ = s.Create(ctx, vfs.Call{}, nil, []byte("f"), vfs.CreateArgs{})
		close(done)
	}()
	select {
	case <-h.Reached():
	case <-time.After(backstop):
		t.Fatal("the held Create never arrived")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(backstop):
		t.Fatal("the held Create outlived its context")
	}
	if !reached(reach) {
		t.Error("the Create whose context ended did not reach inner")
	}
}

// filled is a Service whose Read fills dst with its offsets and answers all
// of it, at the end, and whose Copy answers every byte of its extents copied
// under copiedVerifier; every other call is Null's.
type filled struct{ vfstest.Null }

// copiedVerifier is the verifier filled's Copy answers.
var copiedVerifier = vfs.Verifier{1, 2, 3, 4, 5, 6, 7, 8}

func (filled) Copy(_ context.Context, _ vfs.Call, a vfs.CopyArgs) (vfs.CopyResult, error) {
	var n int64
	for _, x := range a.Extents {
		n += x.Len
	}
	return vfs.CopyResult{N: n, Verifier: copiedVerifier}, nil
}

func (filled) Read(_ context.Context, _ vfs.Call, _ vfs.OpenRef, _ int64, dst []byte) (vfs.ReadResult, error) {
	for i := range dst {
		dst[i] = byte(i + 1)
	}
	return vfs.ReadResult{N: len(dst), EOF: true}, nil
}

// A torn Read reaches inner and answers the first n bytes of inner's answer,
// at most all of it, not at the end, with the tear's error; the Read after it
// passes through whole. A Read inner refuses answers the refusal, and Tear on
// a method whose answer is no bytes panics.
func TestTearCutsAReadsAnswer(t *testing.T) {
	for _, c := range []struct {
		name  string
		n     int
		wantN int
	}{
		{"after 3 of 8 bytes", 3, 3},
		{"after no byte", 0, 0},
		{"past the answer", 100, 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := vfstest.Faults(filled{})
			s.Tear(vfs.OpRead, c.n, errFault)
			dst := make([]byte, 8)
			rd, err := s.Read(t.Context(), vfs.Call{}, vfs.OpenRef{}, 0, dst)
			n, eof := rd.N, rd.EOF
			if n != c.wantN || eof || err != errFault {
				t.Errorf("the torn Read answered %d, eof %v, %v; want %d, eof false, the tear's error", n, eof, err, c.wantN)
			}
			if dst[0] != 1 {
				t.Errorf("the torn Read left %x, want inner's bytes", dst)
			}
			if rd, err := s.Read(t.Context(), vfs.Call{}, vfs.OpenRef{}, 0, dst); rd.N != 8 || !rd.EOF || err != nil {
				t.Errorf("the Read after it answered %d, eof %v, %v; want 8, eof true, nil", rd.N, rd.EOF, err)
			}
		})
	}

	inner := vfstest.Faults(filled{})
	inner.Fail(vfs.OpRead, vfs.ErrAccess)
	s := vfstest.Faults(inner)
	s.Tear(vfs.OpRead, 3, errFault)
	if rd, err := s.Read(t.Context(), vfs.Call{}, vfs.OpenRef{}, 0, make([]byte, 8)); rd.N != 0 || err != vfs.ErrAccess {
		t.Errorf("a torn Read inner refuses answered %d, %v; want 0, inner's refusal", rd.N, err)
	}

	defer func() {
		if recover() == nil {
			t.Error("Tear of Write did not panic")
		}
	}()
	s.Tear(vfs.OpWrite, 3, errFault)
}

// A scripted ClientByName answers its flags and no record in inner's place,
// fires once, and the call after it passes through to inner.
func TestAnswerClientByNameFiresOnce(t *testing.T) {
	inner := vfstest.Faults(vfstest.Null{})
	reach := inner.Hold(vfs.OpClientByName)
	reach.Release()
	s := vfstest.Faults(inner)
	s.AnswerClientByName(true, false)

	rec, found, same, err := s.ClientByName(t.Context(), vfs.Call{}, vfs.ProtocolNFSv4, nil)
	if err != nil || !found || same || rec.ID != 0 {
		t.Errorf("ClientByName answered %+v, %v, %v, %v, want no record, found, not same", rec, found, same, err)
	}

	if reached(reach) {
		t.Error("the scripted ClientByName reached inner, want the armed answer in its place")
	}

	_, _, _, _ = s.ClientByName(t.Context(), vfs.Call{}, vfs.ProtocolNFSv4, nil)

	if !reached(reach) {
		t.Error("the call after the answer did not reach inner")
	}
}

// A held Renew answers what its hold says once released: the status the test
// scripted, or the error, in inner's place, and inner is never reached.
func TestHoldEndsInAnArmedAnswerOrError(t *testing.T) {
	st := vfs.ClientStatus{AdminRevoked: true}

	for name, arm := range map[string]func(*vfstest.Hold){
		"answer": func(h *vfstest.Hold) { h.AnswerRenew(st) },
		"error":  func(h *vfstest.Hold) { h.Fail(errFault) },
	} {
		t.Run(name, func(t *testing.T) {
			inner := vfstest.Faults(vfstest.Null{})
			reach := inner.Hold(vfs.OpRenew)
			reach.Release()
			s := vfstest.Faults(inner)
			h := s.Hold(vfs.OpRenew)
			arm(h)

			type res struct {
				st  vfs.ClientStatus
				err error
			}

			done := make(chan res, 1)

			go func() {
				got, err := s.Renew(t.Context(), vfs.Call{}, 0)
				done <- res{got, err}
			}()

			select {
			case <-h.Reached():
			case <-time.After(backstop):
				t.Fatal("the held Renew never arrived")
			}

			h.Release()

			select {
			case got := <-done:
				if name == "answer" && (got.err != nil || !got.st.AdminRevoked) {
					t.Errorf("the held Renew answered %+v, %v, want %+v", got.st, got.err, st)
				}

				if name == "error" && !errors.Is(got.err, errFault) {
					t.Errorf("the held Renew answered %v, want the armed error", got.err)
				}
			case <-time.After(backstop):
				t.Fatal("the released Renew never returned")
			}

			if reached(reach) {
				t.Error("the held Renew reached inner, want the armed answer in its place")
			}
		})
	}
}

// A torn Copy reaches inner and answers at most n of the bytes inner copied,
// inner's verifier kept, with the tear's error, nil for the short count a copy
// ended at its deadline answers; the Copy after it passes through whole. A
// Copy inner refuses answers the refusal.
func TestTearCutsACopysCount(t *testing.T) {
	const copied = 8 // the bytes the extent below asks filled to copy
	extent := vfs.CopyArgs{Extents: []vfs.Extent{{Len: copied}}}
	for _, c := range []struct {
		name  string
		n     int
		err   error
		wantN int64
	}{
		{"short of the copy, at its deadline", 3, nil, 3},
		{"short of the copy, failing after", 3, errFault, 3},
		{"past the copy", 100, nil, copied},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := vfstest.Faults(filled{})
			s.Tear(vfs.OpCopy, c.n, c.err)
			r, err := s.Copy(t.Context(), vfs.Call{}, extent)
			if r.N != c.wantN || r.Verifier != copiedVerifier || err != c.err {
				t.Errorf("the torn Copy answered %d, verifier %x, %v; want %d, inner's verifier %x, %v", r.N, r.Verifier, err, c.wantN, copiedVerifier, c.err)
			}
			if r, err := s.Copy(t.Context(), vfs.Call{}, extent); r.N != copied || err != nil {
				t.Errorf("the Copy after it answered %d, %v; want %d, nil", r.N, err, copied)
			}
		})
	}

	inner := vfstest.Faults(filled{})
	inner.Fail(vfs.OpCopy, vfs.ErrAccess)
	s := vfstest.Faults(inner)
	s.Tear(vfs.OpCopy, 3, nil)
	if r, err := s.Copy(t.Context(), vfs.Call{}, extent); r.N != 0 || err != vfs.ErrAccess {
		t.Errorf("a torn Copy inner refuses answered %d, %v; want 0, inner's refusal", r.N, err)
	}
}

// A Hold reports the hold its call's context carried as the call arrived:
// the bound WithHold set, a zero one included, and none on a context that
// carries none.
func TestHoldBoundIsTheHoldTheCallCarried(t *testing.T) {
	for name, c := range map[string]struct {
		ctx    context.Context
		want   time.Duration
		wantOK bool
	}{
		"a hold":      {vfs.WithHold(t.Context(), 7*time.Second), 7 * time.Second, true},
		"a zero hold": {vfs.WithHold(t.Context(), 0), 0, true},
		"no hold":     {t.Context(), 0, false},
	} {
		s := vfstest.Faults(vfstest.Null{})
		h := s.Hold(vfs.OpWrite)
		h.Release()
		if _, err := s.Write(c.ctx, vfs.Call{}, vfs.OpenRef{}, 0, nil, vfs.Unstable); err != nil {
			t.Fatalf("%s: the released Write: %v", name, err)
		}
		if got, ok := h.Bound(); got != c.want || ok != c.wantOK {
			t.Errorf("%s: Bound() = %v, %v; want %v, %v", name, got, ok, c.want, c.wantOK)
		}
	}
}

// gate is a wait gate of places places, which counts the admits it answered
// and the places given back: the caller's input, as an adapter's session is.
type gate struct {
	places            int32
	taken, admits, in atomic.Int32
}

func (g *gate) admit() (func(), bool) {
	g.admits.Add(1)
	for {
		n := g.taken.Load()
		if n >= g.places {
			return nil, false
		}
		if g.taken.CompareAndSwap(n, n+1) {
			g.in.Add(1)
			return func() { g.taken.Add(-1) }, true
		}
	}
}

// A call held by Clone waits as the service waits behind a clone: with no
// hold or a zero one it is answered DelayClone at once and asks no gate; with
// a gate that refuses, DelayClone at once; admitted, it holds its place until
// Release, then passes through to inner with the place given back. A wait
// that ends on its hold, or on its context, answers DelayClone and gives its
// place back too.
func TestHoldCloneWaitsThroughTheGate(t *testing.T) {
	delay := func(err error) bool {
		var d *vfs.Delay
		return errors.As(err, &d) && d.Cause == vfs.DelayClone
	}
	write := func(ctx context.Context, s *vfstest.FaultService) <-chan error {
		ch := make(chan error, 1)
		go func() {
			_, err := s.Write(ctx, vfs.Call{}, vfs.OpenRef{}, 0, nil, vfs.Unstable)
			ch <- err
		}()
		return ch
	}
	arrived := func(t *testing.T, h *vfstest.Hold) {
		t.Helper()
		select {
		case <-h.Reached():
		case <-time.After(backstop):
			t.Fatalf("the cloned Write never arrived within %v", backstop)
		}
	}
	answer := func(t *testing.T, ch <-chan error, what string) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(backstop):
			t.Fatalf("%s did not answer within %v", what, backstop)
			return nil
		}
	}

	t.Run("no hold", func(t *testing.T) {
		for name, ctx := range map[string]context.Context{"none": t.Context(), "zero": vfs.WithHold(t.Context(), 0)} {
			g := &gate{places: 1}
			s := vfstest.Faults(vfstest.Null{})
			s.Hold(vfs.OpWrite).Clone()
			if err := answer(t, write(vfs.WithWaitGate(ctx, g.admit), s), name); !delay(err) {
				t.Errorf("a cloned Write with %s hold answered %v, want DelayClone at once", name, err)
			}
			if n := g.admits.Load(); n != 0 {
				t.Errorf("a cloned Write with %s hold asked the gate %d times, want 0", name, n)
			}
		}
	})

	t.Run("refused and admitted", func(t *testing.T) {
		inner := vfstest.Faults(vfstest.Null{})
		reach := inner.Hold(vfs.OpWrite)
		reach.Release()
		s := vfstest.Faults(inner)
		g := &gate{places: 1}
		ctx := vfs.WithWaitGate(vfs.WithHold(t.Context(), backstop), g.admit)

		first := s.Hold(vfs.OpWrite).Clone()
		s.Hold(vfs.OpWrite).Clone()
		waited := write(ctx, s)
		arrived(t, first)
		if err := answer(t, write(ctx, s), "the Write past the gate's place"); !delay(err) {
			t.Errorf("a cloned Write past the gate's place answered %v, want DelayClone at once", err)
		}
		if got := g.taken.Load(); got != 1 {
			t.Errorf("places taken while one Write waits: %d, want 1", got)
		}
		if reached(reach) {
			t.Error("a waiting or refused Write reached inner")
		}
		first.Release()
		if err := answer(t, waited, "the admitted Write"); err != nil {
			t.Errorf("the admitted Write once released: %v, want inner's answer", err)
		}
		if !reached(reach) {
			t.Error("the released Write did not reach inner")
		}
		if got, admits := g.taken.Load(), g.admits.Load(); got != 0 || admits != 2 {
			t.Errorf("after the release: %d places taken, %d admits; want 0 and 2, one per Write", got, admits)
		}
	})

	for name, end := range map[string]func(t *testing.T) (context.Context, func()){
		"the hold runs out": func(t *testing.T) (context.Context, func()) {
			// No clock reaches the hold's timer: the real 20 ms hold running
			// out within the backstop is the assertion.
			return vfs.WithHold(t.Context(), 20*time.Millisecond), func() {}
		},
		"the context ends": func(t *testing.T) (context.Context, func()) {
			ctx, cancel := context.WithCancel(t.Context())
			return vfs.WithHold(ctx, backstop), cancel
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := vfstest.Faults(vfstest.Null{})
			g := &gate{places: 1}
			ctx, cancel := end(t)
			h := s.Hold(vfs.OpWrite).Clone()
			ch := write(vfs.WithWaitGate(ctx, g.admit), s)
			arrived(t, h)
			cancel()
			if err := answer(t, ch, "the waiting Write"); !delay(err) {
				t.Errorf("a cloned Write whose wait ended as %s answered %v, want DelayClone", name, err)
			}
			if got := g.taken.Load(); got != 0 {
				t.Errorf("places taken once %s: %d, want 0", name, got)
			}
		})
	}
}
