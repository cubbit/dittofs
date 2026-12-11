package flaky

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// src wraps a test body in a file that imports what the cases use.
func src(body string) []byte {
	return []byte(`package p

import (
	"context"
	"net"
	"os"
	"runtime"
	"testing"
	"time"
	clk "time"
)

var _, _, _ = context.Background, net.Listen, clk.Now

func TestX(t *testing.T) {
` + body + `
}
`)
}

// Each shape is reported on its line under its scenario, and the safe form
// next to it is not reported at all.
func TestScan(t *testing.T) {
	for _, c := range []struct {
		name, body string
		want       []string // "scenario@line in body", line 1 is the body's first
	}{
		{"sleep then check", "time.Sleep(time.Second)\nif x := 1; x != 1 {}", []string{"S1@1"}},
		{"sleep between polls", "for !done() {\n\ttime.Sleep(time.Millisecond)\n}", nil},
		{"aliased time", "clk.Sleep(1)", []string{"S1@1"}},
		{"wall time asserted", "start := time.Now()\nif time.Since(start) > time.Second {}", []string{"S2@2"}},
		{"wall time through a name", "start := time.Now()\nelapsed := time.Since(start)\nif elapsed >= limit {}", []string{"S2@3"}},
		{"wall time in seconds", "if time.Since(start).Seconds() > 1 {}", []string{"S2@1"}},
		{"wall time declared", "var elapsed = time.Since(start)\nif elapsed > limit {}", []string{"S2@2"}},
		{"wall time left", "if time.Until(deadline) < time.Second {}", []string{"S2@1"}},
		{"wall time as a difference", "if time.Now().Sub(start) > time.Second {}", []string{"S2@1"}},
		{"name from another function", "d := time.Since(t0)\n_ = d\n}\n\nfunc other() {\nif d > 5 {}", nil},
		{"wall time logged", "t.Log(time.Since(time.Now()))", nil},
		{"short window", "ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)\n_, _ = ctx, cancel", []string{"S3@1"}},
		{"seconds in milliseconds", "ctx, cancel := context.WithTimeout(context.Background(), (30000 * time.Millisecond))\n_, _ = ctx, cancel", nil},
		{"window as a division", "ctx, cancel := context.WithTimeout(context.Background(), time.Second/10)\n_, _ = ctx, cancel", []string{"S3@1"}},
		{"window it cannot read", "ctx, cancel := context.WithTimeout(context.Background(), n*time.Millisecond)\n_, _ = ctx, cancel", nil},
		{"sleep in a table subtest", "for _, c := range cases {\n\tt.Run(c, func(t *testing.T) {\n\t\ttime.Sleep(time.Millisecond)\n\t})\n}", []string{"S1@3"}},
		{"deadline of a poll", "start := time.Now()\nfor !done() {\n\tif time.Since(start) > time.Second {\n\t\tt.Fatal(\"late\")\n\t}\n}", nil},
		{"goroutine stacks", "buf := make([]byte, 1<<20)\n_ = runtime.Stack(buf, true)", nil},
		{"window in parentheses", "ctx, cancel := context.WithTimeout(context.Background(), (100 * time.Millisecond))\n_, _ = ctx, cancel", []string{"S3@1"}},
		{"already expired", "ctx, cancel := context.WithTimeout(context.Background(), 0)\n_, _ = ctx, cancel", nil},
		{"poll inside a subtest", "t.Run(c, func(t *testing.T) {\n\tfor !done() {\n\t\ttime.Sleep(time.Millisecond)\n\t}\n})", nil},
		{"generous window", "ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)\n_, _ = ctx, cancel", nil},
		{"nothing arrives", "select {\ncase <-ch:\ncase <-time.After(10 * time.Millisecond):\n}", nil},
		{"goroutine order", "go f()\nruntime.Gosched()", []string{"S7@2"}},
		{"yield between polls", "for !done() {\n\truntime.Gosched()\n}", nil},
		{"one allocation pass", "defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))", nil},
		{"nested on one line", "defer os.Setenv(\"A\", os.Getenv(\"B\"))\nos.Setenv(\"C\", f(os.Setenv(\"D\", \"\")))", []string{"S9@1", "S9@2"}},
		{"sleep in the post statement", "for deadline := time.Now().Add(time.Second); !done(); time.Sleep(time.Millisecond) {\n\tif time.Now().After(deadline) {\n\t\tt.Fatal(\"late\")\n\t}\n}", nil},
		{"fixed port", `net.Listen("tcp", "127.0.0.1:12049")`, []string{"S8@1"}},
		{"fixed localhost port", `dial("localhost:8080")`, []string{"S8@1"}},
		{"port zero", `net.Listen("tcp", "127.0.0.1:0")`, nil},
		{"port helper it cannot judge", "p := freePort(t)\n_ = p", nil},
		{"process env", `os.Setenv("A", "b")` + "\nos.Chdir(dir)", []string{"S9@1", "S9@2"}},
		{"test env", `t.Setenv("A", "b")`, nil},
		{"unset beside t.Setenv", "t.Setenv(k, \"\")\nos.Unsetenv(k)", nil},
		{"unset before t.Setenv", "os.Unsetenv(k)\nt.Setenv(k, \"\")", []string{"S9@1"}},
		{"unset of another name", "t.Setenv(k, \"\")\nos.Unsetenv(j)", []string{"S9@2"}},
		{"unset beside another receiver's Setenv", "cfg.Setenv(k)\nos.Unsetenv(k)", []string{"S9@2"}},
		{"unset beside os.Setenv", "os.Setenv(k, \"\")\nos.Unsetenv(k)", []string{"S9@1", "S9@2"}},
		{"unset beside a sibling subtest's t.Setenv", "t.Run(\"a\", func(t *testing.T) {\n\tt.Setenv(k, \"\")\n})\nt.Run(\"b\", func(t *testing.T) {\n\tos.Unsetenv(k)\n})", []string{"S9@5"}},
		{"unset after t.Setenv of the parent", "t.Setenv(k, \"\")\nt.Run(\"a\", func(t *testing.T) {\n\tos.Unsetenv(k)\n})", nil},
		{"same call twice around another hit", "os.Setenv(\"A\", \"1\"); os.Stdout = w; os.Setenv(\"B\", \"2\")", []string{"S9@1", "S9@1"}},
		{"two shapes on one line", "os.Setenv(\"A\", \"b\"); time.Sleep(1)", []string{"S1@1", "S9@1"}},
		{"wall time held in a duration", "d := time.Since(s)\nif d.Milliseconds() > 100 {}", []string{"S2@2"}},
		{"unset in a cleanup", "t.Cleanup(func() { os.Unsetenv(\"K\") })", nil},
		{"stdout put back in a cleanup", "old := os.Stdout\nt.Cleanup(func() { os.Stdout = old })", nil},
		{"stdout swapped", "os.Stdout = w", []string{"S9@1"}},
		{"wall clock expiry", "if time.Now().After(deadline) {}", []string{"S11@1"}},
		{"wall clock expiry as the argument", "if deadline.Before(time.Now()) {}", []string{"S11@1"}},
		{"clock expiry", "if clock.Now().After(deadline) {}", nil},
		{"process counters", "var m runtime.MemStats\nruntime.ReadMemStats(&m)\nn := runtime.NumGoroutine()\n_ = n", []string{"S19@2", "S19@3"}},
		{"advance while sleeping", "for i := 0; i < 10; i++ {\n\tclock.Advance(time.Second)\n\ttime.Sleep(time.Millisecond)\n}", []string{"S20@2"}},
		{"advance while polling", "for !ok() {\n\tclock.Advance(time.Second)\n\tsuite.Eventually(t, ok)\n}", []string{"S20@2"}},
		{"advance under a deadline", "start := time.Now()\nfor time.Since(start) < 5*time.Second {\n\tclock.Advance(time.Second)\n}", []string{"S20@3"}},
		{"advance around a subtest that sleeps", "for _, c := range cases {\n\tclock.Advance(time.Second)\n\tt.Run(c, func(t *testing.T) {\n\t\ttime.Sleep(time.Millisecond)\n\t})\n}", []string{"S1@4"}},
		{"advance under a Before deadline", "deadline := time.Now().Add(5 * time.Second)\nfor time.Now().Before(deadline) {\n\tclock.Advance(time.Second)\n}", []string{"S20@3"}},
		{"advance under an After deadline", "deadline := time.Now().Add(5 * time.Second)\nfor deadline.After(time.Now()) {\n\tclock.Advance(time.Second)\n}", []string{"S20@3"}},
		{"advance alone", "for i := 0; i < 10; i++ {\n\tclock.Advance(time.Second)\n}", nil},
		{"shadowed import", "time := fake{}\ntime.Sleep(1)", []string{"S1@2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			hits, err := Scan("x_test.go", src(c.body))
			if err != nil {
				t.Fatal(err)
			}
			got := []string{}
			for _, h := range hits {
				if h.Why == "" {
					t.Errorf("%s at %d has no reason", h.Scenario, h.Line)
				}
				got = append(got, fmt.Sprintf("%s@%d", h.Scenario, h.Line-bodyLine+1))
			}
			if !slices.Equal(got, append([]string{}, c.want...)) {
				t.Errorf("hits %v, want %v", got, c.want)
			}
		})
	}
}

// bodyLine is the line the body starts on in src.
var bodyLine = strings.Count(string(src("")[:strings.Index(string(src("")), "func TestX")]), "\n") + 2

// A //line directive moves the line the parser reports, not the line the
// file holds: two sleeps stay two hits, on their own lines.
func TestScanPhysicalLines(t *testing.T) {
	code := "package p\n\nimport \"time\"\n\n//line same.go:50\nfunc a() { time.Sleep(1) }\n\n//line same.go:50\nfunc b() { time.Sleep(1) }\n"
	hits, err := Scan("x_test.go", []byte(code))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].Line != 6 || hits[1].Line != 9 {
		t.Errorf("hits %+v, want lines 6 and 9", hits)
	}
}

func TestScanRefusesBrokenSource(t *testing.T) {
	if _, err := Scan("x_test.go", []byte("package p\nfunc {")); err == nil || !strings.Contains(err.Error(), "x_test.go") {
		t.Errorf("Scan of broken source: %v, want a parse error naming the file", err)
	}
}
