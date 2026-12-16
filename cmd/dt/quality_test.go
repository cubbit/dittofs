package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// dt quality summary counts the baselines of the week and of the week before
// from git, at the last commit before each week's end, and with no token says
// the nightly runs, the pull requests and the bug issues weren't read, in
// both formats; it refuses a format it doesn't write, an --until that isn't
// a time and a --branch that isn't a branch's name.
func TestQualitySummary(t *testing.T) {
	root := t.TempDir()
	git := func(date string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=dt", "-c", "user.email=dt@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		if date != "" {
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	test := func(sleeps int) string {
		return "package a\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestA(t *testing.T) {\n" + strings.Repeat("\ttime.Sleep(1)\n", sleeps) + "}\n"
	}
	git("", "init", "-q")
	writeFile(t, filepath.Join(root, "test/suites.yaml"), "version: 1\nsuites: {}\n")
	writeFile(t, filepath.Join(root, "a_test.go"), test(1))
	git("2026-12-01T10:00:00Z", "add", "-A")
	git("2026-12-01T10:00:00Z", "commit", "-qm", "first")
	before := git("", "rev-parse", "HEAD")
	writeFile(t, filepath.Join(root, "a_test.go"), test(2))
	git("2026-12-10T10:00:00Z", "commit", "-qam", "second")
	after := git("", "rev-parse", "HEAD")
	t.Chdir(root)
	t.Setenv("GITHUB_TOKEN", "")

	md := filepath.Join(t.TempDir(), "quality.md")
	out, err := dt(t, "quality", "summary", "--format", "slack", "--until", "2026-12-12T00:00:00Z", "--md", md)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"*Weekly quality: 5 Dec 2026 00:00 to 12 Dec 2026 00:00 UTC, beside the week before*\n",
		"Baselines at " + after[:10] + ", last week at " + before[:10] + ":\n",
		"time.Sleep calls in tests: 2 (up 1)\n",
		"Flaky tests: not read (last week not read)\n",
		"The nightly runs of this week were not read: reading the runs' artifacts needs a token in GITHUB_TOKEN",
		"The merged pull requests of last week were not read: reading pull requests and issues needs a token in GITHUB_TOKEN",
		"The bug issues of this week were not read: ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dt quality summary lacks %q:\n%s", want, out)
		}
	}
	data, err := os.ReadFile(md)
	if err != nil {
		t.Fatal(err)
	}
	if want := "| `time.Sleep` calls in tests | 2 | 1 | up 1 |\n"; !strings.Contains(string(data), want) {
		t.Errorf("--md lacks %q:\n%s", want, data)
	}

	for args, want := range map[string]string{
		"--format|text":   `--format "text" is not one of md, slack`,
		"--until|Friday":  `--until "Friday" is not an RFC 3339 time`,
		"--until|2026-12": `--until "2026-12" is not an RFC 3339 time`,
		"--branch|a b":    `--branch: "a b" is not a branch name`,
	} {
		if _, err := dt(t, append([]string{"quality", "summary"}, strings.Split(args, "|")...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("dt quality summary %s: %v, want %s", strings.ReplaceAll(args, "|", " "), err, want)
		}
	}
}
