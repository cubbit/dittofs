package pool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/archtest"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

var denied = &remote.DeniedError{Cause: remote.CauseQuota, Code: "QuotaExceeded"}

// rfcTable is RFC 3 §1.3's error table, typed from the RFC: for each error
// var of RFC 4's set, named, the error a store returns for it and its verdict
// on a put and on a get. A fetch's ErrCorrupt is a verification re-get,
// counted nowhere toward health.
var rfcTable = []struct {
	name     string
	sentinel error // the var called name
	err      error
	put, get verdict
}{
	{"ErrNotFound", remote.ErrNotFound, remote.ErrNotFound, verdict{}, verdict{}},
	{"ErrInvalid", remote.ErrInvalid, remote.ErrInvalid, verdict{}, verdict{}},
	{"ErrDenied", remote.ErrDenied, denied, verdict{counts: true, cause: denied}, verdict{counts: true, cause: denied}},
	{"ErrThrottled", remote.ErrThrottled, remote.ErrThrottled, verdict{retry: throttledRetry}, verdict{retry: throttledRetry}},
	{"ErrTransient", remote.ErrTransient, remote.ErrTransient,
		verdict{retry: errorRetry, counts: true, cause: remote.ErrTransient},
		verdict{retry: errorRetry, counts: true, cause: remote.ErrTransient}},
	{"ErrCorrupt", remote.ErrCorrupt, remote.ErrCorrupt, verdict{retry: errorRetry, counts: true, cause: remote.ErrCorrupt}, verdict{retry: verifyRetry}},
	// ErrMalformed matches ErrCorrupt; its put verdict pins that it is matched first.
	{"ErrMalformed", remote.ErrMalformed, remote.ErrMalformed, verdict{}, verdict{}},
}

var dirs = []remote.Direction{remote.DirPut, remote.DirGet}

func dirName(d remote.Direction) string {
	if d == remote.DirPut {
		return "put"
	}
	return "get"
}

func TestClassifyGivesEachErrorOfTheSetItsRow(t *testing.T) {
	for _, row := range rfcTable {
		for _, d := range dirs {
			want := row.put
			if d == remote.DirGet {
				want = row.get
			}
			err := fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", row.err))
			if got := classify(err, d); got != want {
				t.Errorf("classify(%s wrapped twice, %s) = %+v, want %+v", row.name, dirName(d), got, want)
			}
		}
	}
}

func TestClassifyKeepsADenialWithoutItsTypeAsErrDenied(t *testing.T) {
	want := verdict{counts: true, cause: remote.ErrDenied}
	for _, d := range dirs {
		if got := classify(fmt.Errorf("op: %w", remote.ErrDenied), d); got != want {
			t.Errorf("classify(bare ErrDenied wrapped, %s) = %+v, want %+v", dirName(d), got, want)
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
		for _, d := range dirs {
			if got := classify(err, d); got != (verdict{}) {
				t.Errorf("classify(%v, %s) = %+v, want no retry and no count", err, dirName(d), got)
			}
		}
	}
}

// TestClassifyTableNamesEveryErrorOfTheSet fails when pkg/remote exports an
// error var the table has no row for, or a row's error is not its named var.
// The set is pkg/remote's exported vars of static type error; pkg/remote's own
// errorVars test covers its other package-level vars.
func TestClassifyTableNamesEveryErrorOfTheSet(t *testing.T) {
	exports, err := archtest.Exports(archtest.ExportImporter("."), "github.com/cubbit/dittofs/pkg/remote", "../../remote")
	if err != nil {
		t.Fatalf("pkg/remote's exports: %v", err)
	}

	var set []string
	for _, line := range exports {
		if name, ok := strings.CutPrefix(line, "var "); ok {
			if name, ok = strings.CutSuffix(name, " error"); ok {
				set = append(set, name)
			}
		}
	}
	if len(set) == 0 {
		t.Fatal("pkg/remote exports no error var; the error set moved")
	}

	if len(rfcTable) != len(set) {
		t.Errorf("the table has %d rows, want one per exported error var, %d: %v", len(rfcTable), len(set), set)
	}
	var named []string
	for i, row := range rfcTable {
		named = append(named, row.name)
		if !errors.Is(row.err, row.sentinel) {
			t.Errorf("row %s: its error %v is not remote.%s", row.name, row.err, row.name)
		}
		for _, other := range rfcTable[:i] {
			if other.sentinel == row.sentinel {
				t.Errorf("rows %s and %s share one sentinel, want each var once", other.name, row.name)
			}
		}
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

func TestTriesSlowTailAllowed(t *testing.T) {
	if !(tries{}).slowTailAllowed() {
		t.Errorf("slowTailAllowed on a fresh transfer = false, want true")
	}
	var tr tries
	tr.next(slowTailRetry)
	if tr.slowTailAllowed() {
		t.Errorf("slowTailAllowed after one slow tail = true, want false")
	}
	if !(tries{errors: 2}).slowTailAllowed() {
		t.Errorf("slowTailAllowed with two error attempts made = false, want true")
	}
	if (tries{errors: 3}).slowTailAllowed() {
		t.Errorf("slowTailAllowed with three error attempts made = true, want false")
	}
}

func TestTriesRetriesASlowTailOnce(t *testing.T) {
	var tr tries
	if !tr.next(slowTailRetry) {
		t.Fatalf("a fresh transfer's first slow tail refused, want a retry")
	}
	if tr.next(slowTailRetry) {
		t.Fatalf("a second slow tail allowed a retry, want refused")
	}

	tr = tries{}
	tr.next(slowTailRetry)
	for i := 1; i <= 2; i++ {
		if !tr.next(errorRetry) {
			t.Fatalf("after a slow tail, error ending %d refused, want a retry", i)
		}
	}
	if tr.next(errorRetry) {
		t.Fatalf("a slow tail and three error endings allowed a fifth attempt, want refused")
	}
}

// A transfer's verification re-gets are bounded apart from its slow tail, at
// one, and count toward the four error attempts: after three error endings
// none is allowed.
func TestTriesReGetsOnceWithinTheErrorBound(t *testing.T) {
	var tr tries
	if !tr.next(verifyRetry) {
		t.Fatalf("a fresh transfer's first verification ending refused, want a re-get")
	}
	if tr.next(verifyRetry) {
		t.Fatalf("a second verification ending allowed a re-get, want refused")
	}
	if !tr.next(slowTailRetry) {
		t.Fatalf("a slow tail after a re-get refused, want its own retry")
	}
	if !tr.next(errorRetry) {
		t.Fatalf("an error ending after a re-get and a slow tail refused, want the fourth attempt")
	}
	if tr.next(errorRetry) {
		t.Fatalf("a re-get, a slow tail and two error endings allowed a fifth attempt, want refused")
	}

	tr = tries{errors: maxErrorAttempts - 1}
	if tr.next(verifyRetry) {
		t.Fatalf("a verification ending after three error endings allowed a fifth attempt, want refused")
	}
}

func TestBackoffIsBoundedAndRepeatable(t *testing.T) {
	var name remote.Name
	for _, k := range []retryKind{errorRetry, throttledRetry, slowTailRetry} {
		for _, attempt := range []int{1, 2, 3, 4, 5, 6, 7, 40, 64} {
			ceiling := min(5*time.Second, 100*time.Millisecond<<min(attempt, backoffMaxShift))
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

// The draws of 1,000 names at one store fill every tenth of the ceiling, at
// attempts whose ceiling doubles (1, 3) and where the 5 s cap binds (6).
func TestBackoffSpreadsTheNamesOfOneStore(t *testing.T) {
	for _, c := range []struct {
		attempt int
		ceiling time.Duration
	}{{1, 200 * time.Millisecond}, {3, 800 * time.Millisecond}, {6, 5 * time.Second}} {
		var buckets [10]int
		var name remote.Name
		for i := range 1000 {
			name[0], name[1] = byte(i), byte(i>>8)
			got := backoff(7, name, errorRetry, c.attempt)
			if got < 0 || got > c.ceiling {
				t.Fatalf("backoff(attempt %d) = %v, want in [0, %v]", c.attempt, got, c.ceiling)
			}
			buckets[min(int(got*10/c.ceiling), 9)]++
		}
		for b, n := range buckets {
			if n == 0 {
				t.Errorf("attempt %d: no draw of 1,000 names fell in tenth %d of [0, %v]: %v", c.attempt, b, c.ceiling, buckets)
			}
		}
	}
}

func TestBackoffReadsANegativeAttemptAsZero(t *testing.T) {
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("backoff(attempt -3) panicked (%v), want the attempt clamped to zero", p)
		}
	}()
	var name remote.Name
	if got, want := backoff(7, name, errorRetry, -3), backoff(7, name, errorRetry, 0); got != want {
		t.Fatalf("backoff(attempt -3) = %v, want backoff(attempt 0) = %v", got, want)
	}
}

func TestFixedValuesAreRFCFigures(t *testing.T) {
	for _, c := range []struct {
		name      string
		got, want int64
	}{
		{"maxErrorAttempts", maxErrorAttempts, 4},
		{"maxThrottledAttempts", maxThrottledAttempts, 8},
		{"maxVerifyRegets", maxVerifyRegets, 1},
		{"backoffBase", int64(backoffBase), int64(100 * time.Millisecond)},
		{"backoffCap", int64(backoffCap), int64(5 * time.Second)},
		{"tokenTenths", tokenTenths, 10},
		{"refundTenths", refundTenths, 1},
		{"reserveDen", reserveDen, 4},
		{"tailWindow", int64(tailWindow), int64(60 * time.Second)},
		{"tailPercentile", tailPercentile, 90},
		{"tailSharePercent", tailSharePercent, 5},
		{"firstByteBound", int64(firstByteBound), int64(10 * time.Second)},
		{"floorRate", floorRate, 64 << 10},
		{"floorWindow", int64(floorWindow), int64(30 * time.Second)},
		{"trickleDen", trickleDen, 4},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d (RFC 3 §2.10)", c.name, c.got, c.want)
		}
	}
}

// The retry kind is an input of the draw: an error retry and a throttled retry
// of one name, at one store and attempt, wait different times.
func TestBackoffDrawsEachKindApart(t *testing.T) {
	const names, attempt = 100, 3
	same := 0
	var name remote.Name
	for i := range names {
		name[0] = byte(i)
		if backoff(7, name, errorRetry, attempt) == backoff(7, name, throttledRetry, attempt) {
			same++
		}
	}
	if same > names/2 {
		t.Fatalf("%d of %d names drew the same wait for an error and a throttled retry, want at most %d", same, names, names/2)
	}
}
