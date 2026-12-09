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
		{"wall time logged", "t.Log(time.Since(time.Now()))", nil},
		{"short window", "ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)\n_, _ = ctx, cancel", []string{"S3@1"}},
		{"seconds in milliseconds", "ctx, cancel := context.WithTimeout(context.Background(), (30000 * time.Millisecond))\n_, _ = ctx, cancel", nil},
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
		{"free port helper", "p := freePort(t)\n_ = p", nil},
		{"process env", `os.Setenv("A", "b")` + "\nos.Chdir(dir)", []string{"S9@1", "S9@2"}},
		{"test env", `t.Setenv("A", "b")`, nil},
		{"stdout swapped", "os.Stdout = w", []string{"S9@1"}},
		{"wall clock expiry", "if time.Now().After(deadline) {}", []string{"S11@1"}},
		{"clock expiry", "if clock.Now().After(deadline) {}", nil},
		{"process counters", "var m runtime.MemStats\nruntime.ReadMemStats(&m)\nn := runtime.NumGoroutine()\n_ = n", []string{"S19@2", "S19@3"}},
		{"advance while sleeping", "for i := 0; i < 10; i++ {\n\tclock.Advance(time.Second)\n\ttime.Sleep(time.Millisecond)\n}", []string{"S20@2"}},
		{"advance while polling", "for !ok() {\n\tclock.Advance(time.Second)\n\tsuite.Eventually(t, ok)\n}", []string{"S20@2"}},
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

func TestScanRefusesBrokenSource(t *testing.T) {
	if _, err := Scan("x_test.go", []byte("package p\nfunc {")); err == nil || !strings.Contains(err.Error(), "x_test.go") {
		t.Errorf("Scan of broken source: %v, want a parse error naming the file", err)
	}
}
