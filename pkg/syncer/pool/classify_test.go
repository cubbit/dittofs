package pool

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

var denied = &remote.DeniedError{Cause: remote.CauseQuota, Code: "QuotaExceeded"}

// rfcTable is RFC 3 §1.3's error table, typed from the RFC: for each error of
// RFC 4's set, its verdict on a put and on a get. A fetch's ErrCorrupt is
// re-got by the fetcher, not retried here.
var rfcTable = []struct {
	name     string
	err      error
	put, get verdict
}{
	{"ErrNotFound", remote.ErrNotFound, verdict{}, verdict{}},
	{"ErrInvalid", remote.ErrInvalid, verdict{}, verdict{}},
	{"ErrDenied", denied, verdict{counts: true, cause: denied}, verdict{counts: true, cause: denied}},
	{"ErrThrottled", remote.ErrThrottled, verdict{retry: throttledRetry}, verdict{retry: throttledRetry}},
	{"ErrTransient", remote.ErrTransient,
		verdict{retry: errorRetry, counts: true, cause: remote.ErrTransient},
		verdict{retry: errorRetry, counts: true, cause: remote.ErrTransient}},
	{"ErrCorrupt", remote.ErrCorrupt, verdict{retry: errorRetry, counts: true, cause: remote.ErrCorrupt}, verdict{}},
	{"ErrMalformed", remote.ErrMalformed, verdict{}, verdict{}},
}

func TestClassifyGivesEachErrorOfTheSetItsRow(t *testing.T) {
	for _, row := range rfcTable {
		for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
			want := row.put
			if d == remote.DirGet {
				want = row.get
			}
			err := fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", row.err))
			if got := classify(err, d); got != want {
				t.Errorf("classify(%s wrapped twice, direction %d) = %+v, want %+v", row.name, d, got, want)
			}
		}
	}
}

func TestClassifyRetriesAndCountsNoOtherError(t *testing.T) {
	for _, err := range []error{
		errors.New("local"),
		context.Canceled,
		context.DeadlineExceeded,
		fmt.Errorf("decode: %w", keys.ErrMaterialUnavailable),
		keys.ErrMaterialDestroyed,
	} {
		for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
			if got := classify(err, d); got != (verdict{}) {
				t.Errorf("classify(%v, direction %d) = %+v, want no retry and no count", err, d, got)
			}
		}
	}
}

// TestClassifyTableNamesEveryErrorOfTheSet fails when pkg/remote declares an
// error the table above has no row for.
func TestClassifyTableNamesEveryErrorOfTheSet(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "../../remote/errors.go", nil, 0)
	if err != nil {
		t.Fatalf("parse pkg/remote/errors.go: %v", err)
	}

	var set []string
	for _, decl := range f.Decls {
		if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.VAR {
			for _, spec := range g.Specs {
				for _, id := range spec.(*ast.ValueSpec).Names {
					if id.IsExported() {
						set = append(set, id.Name)
					}
				}
			}
		}
	}

	if len(set) == 0 {
		t.Fatal("pkg/remote/errors.go declares no exported var; the error set moved")
	}
	var named []string
	for _, row := range rfcTable {
		named = append(named, row.name)
	}
	for _, name := range set {
		if !slices.Contains(named, name) {
			t.Errorf("remote.%s has no row in the classification table", name)
		}
	}
}

func TestTriesBoundsEachKindApart(t *testing.T) {
	var tr tries
	// Seven throttled endings interleaved with errors: neither counts toward the other.
	for i := 1; i <= 3; i++ {
		if !tr.next(throttledRetry) {
			t.Fatalf("throttled ending %d refused, want a retry", i)
		}
		if !tr.next(errorRetry) {
			t.Fatalf("error ending %d refused, want a retry", i)
		}
	}
	if tr.next(slowTailRetry) {
		t.Fatalf("after three error endings a slow tail allowed a fifth attempt, want refused")
	}
	for i := 4; i <= 7; i++ {
		if !tr.next(throttledRetry) {
			t.Fatalf("throttled ending %d refused, want a retry", i)
		}
	}
	if tr.next(throttledRetry) {
		t.Fatalf("the eighth throttled ending allowed a retry, want refused")
	}
	if got := (tries{}); got.next(noRetry) {
		t.Fatalf("next(noRetry) = true, want false")
	}
}

func TestBackoffIsBoundedAndRepeatable(t *testing.T) {
	var name remote.Name
	for _, k := range []retryKind{errorRetry, throttledRetry} {
		for attempt := 1; attempt <= 7; attempt++ {
			ceiling := min(5*time.Second, 100*time.Millisecond*time.Duration(1<<attempt))
			for i := range 200 {
				name[0], name[1] = byte(i), byte(attempt)
				got := backoff(7, name, k, attempt)
				if got < 0 || got > ceiling {
					t.Fatalf("backoff(kind %d, attempt %d) = %v, want in [0, %v]", k, attempt, got, ceiling)
				}
				if again := backoff(7, name, k, attempt); again != got {
					t.Fatalf("backoff(kind %d, attempt %d) = %v then %v, want the same", k, attempt, got, again)
				}
			}
		}
	}
}

func TestBackoffSpreadsTheNamesOfOneStore(t *testing.T) {
	const attempt = 3
	ceiling := 800 * time.Millisecond
	var buckets [10]int
	var name remote.Name
	for i := range 1000 {
		name[0], name[1] = byte(i), byte(i>>8)
		buckets[min(int(backoff(7, name, errorRetry, attempt)*10/ceiling), 9)]++
	}
	for b, n := range buckets {
		if n == 0 {
			t.Errorf("no draw of 1,000 names fell in tenth %d of [0, %v]: %v", b, ceiling, buckets)
		}
	}
}

func TestFixedValuesAreRFCFigures(t *testing.T) {
	for _, c := range []struct {
		name      string
		got, want int64
	}{
		{"maxErrorAttempts", maxErrorAttempts, 4},
		{"maxThrottledAttempts", maxThrottledAttempts, 8},
		{"backoffBase", int64(backoffBase), int64(100 * time.Millisecond)},
		{"backoffCap", int64(backoffCap), int64(5 * time.Second)},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d (RFC 3 §2.10)", c.name, c.got, c.want)
		}
	}
}
