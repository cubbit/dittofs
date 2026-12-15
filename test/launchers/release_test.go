package launchers

// The packages, the release notes and the install script as shipped. The
// packages install where a package manager may own the folder, and every
// first start the notes or the script show comes after dfs init, since a
// start opens what exists and creates nothing (RFC 13 §2.2).

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	goreleaserFile = "../../.goreleaser.yml"
	repoRoot       = "../.."
)

// goreleaser is the part of .goreleaser.yml these tests read.
type goreleaser struct {
	NFPMs []struct {
		ID     string `yaml:"id"`
		Bindir string `yaml:"bindir"`
	} `yaml:"nfpms"`
	Release struct {
		Header string `yaml:"header"`
	} `yaml:"release"`
}

func readGoreleaser(t *testing.T) goreleaser {
	t.Helper()

	var g goreleaser
	if err := yaml.Unmarshal(readFile(t, goreleaserFile), &g); err != nil {
		t.Fatalf("parsing %s: %v", goreleaserFile, err)
	}

	return g
}

// packageBindir is the folder the named package installs its program to.
func packageBindir(t *testing.T, id string) string {
	t.Helper()

	for _, p := range readGoreleaser(t).NFPMs {
		if p.ID == id {
			return p.Bindir
		}
	}

	t.Fatalf("%s has no nfpms entry %q", goreleaserFile, id)

	return ""
}

// TestPackagesInstallToUsrBin holds both packages to /usr/bin: a package
// that installs under /usr/local/bin owns that folder, and removing it
// deletes the folder when it is left empty.
func TestPackagesInstallToUsrBin(t *testing.T) {
	var ids []string

	for _, p := range readGoreleaser(t).NFPMs {
		ids = append(ids, p.ID)

		if p.Bindir != "/usr/bin" {
			t.Errorf("%s: package %s has bindir %q, want %q",
				goreleaserFile, p.ID, p.Bindir, "/usr/bin")
		}
	}

	if !slices.Equal(ids, []string{"dfs", "dfsctl"}) {
		t.Errorf("%s: packages are %q, want [dfs dfsctl]", goreleaserFile, ids)
	}
}

var (
	// startLine matches a step that starts the node.
	startLine = regexp.MustCompile(
		`systemctl\s+(enable\s+--now|start|restart)\s+dfs\b|\bdfs\s+start\b`)
	// initLine matches the step that creates the installation.
	initLine = regexp.MustCompile(`\bdfs\s+init\b`)
	// dockerRun matches a container run; it starts the node unless its
	// command is init.
	dockerRun = regexp.MustCompile(`\bdocker\s+run\b`)
)

// shellCode is the part of a shell line before its comment: a comment names
// a step without running it.
func shellCode(line string) string {
	if strings.HasPrefix(strings.TrimSpace(line), "#") {
		return ""
	}

	code, _, _ := strings.Cut(line, " #")

	return code
}

// startsBeforeInit returns the steps of one block that start the node with
// no init step above them. Backslash continuations are joined first, so a
// docker run is read with its command, and a shell comment is never a step.
func startsBeforeInit(block string) []string {
	var bad []string

	initSeen := false

	for _, line := range strings.Split(strings.ReplaceAll(block, "\\\n", " "), "\n") {
		code := shellCode(line)

		switch {
		case dockerRun.MatchString(code) && initSpelling.MatchString(code):
			initSeen = true
		case dockerRun.MatchString(code):
			if !initSeen {
				bad = append(bad, strings.TrimSpace(line))
			}
		case initLine.MatchString(code):
			initSeen = true
		case startLine.MatchString(code) && !initSeen:
			bad = append(bad, strings.TrimSpace(line))
		}
	}

	return bad
}

// codeBlocks splits Markdown into its fenced code blocks.
func codeBlocks(md string) []string {
	var (
		blocks []string
		cur    []string
		in     bool
	)

	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if in {
				blocks = append(blocks, strings.Join(cur, "\n"))
				cur = nil
			}

			in = !in

			continue
		}

		if in {
			cur = append(cur, line)
		}
	}

	return blocks
}

// initSteps is how many release notes blocks tell the reader to run dfs init:
// the APT, YUM, Arch Linux and Docker installs, the ones whose next step is a
// start.
const initSteps = 4

// TestReleaseNotesInitBeforeStart refuses a release notes block that starts
// the node before dfs init, since on a new host that start is refused, and
// checks that each install a start follows still names dfs init.
func TestReleaseNotesInitBeforeStart(t *testing.T) {
	blocks := codeBlocks(readGoreleaser(t).Release.Header)
	if len(blocks) == 0 {
		t.Fatalf("%s: the release header has no code block", goreleaserFile)
	}

	naming := 0

	for _, b := range blocks {
		for _, line := range startsBeforeInit(b) {
			t.Errorf("%s release header: %q starts the node before any dfs init",
				goreleaserFile, line)
		}

		if strings.Contains(b, "dfs init") {
			naming++
		}
	}

	if naming != initSteps {
		t.Errorf("%s release header: %d blocks name dfs init, want %d",
			goreleaserFile, naming, initSteps)
	}
}

// brewInstall is a Homebrew install line of the release notes.
var brewInstall = regexp.MustCompile(`(?m)^\s*brew\s+install\b.*$`)

// TestReleaseNotesBrewInstallsCasks checks that the release notes install
// with --cask, as docs/guide/install.md does: the tap publishes only casks
// (homebrew_casks), no formula.
func TestReleaseNotesBrewInstallsCasks(t *testing.T) {
	lines := brewInstall.FindAllString(readGoreleaser(t).Release.Header, -1)
	if len(lines) != 1 {
		t.Fatalf("%s release header: %d brew install lines %q, want 1",
			goreleaserFile, len(lines), lines)
	}

	if !strings.Contains(lines[0], "--cask") {
		t.Errorf("%s release header: %q installs a formula, want --cask",
			goreleaserFile, strings.TrimSpace(lines[0]))
	}
}

// TestStartsBeforeInitReadsEveryForm holds the scanner that
// TestReleaseNotesInitBeforeStart and TestInstallScriptPointsToInit rely on to
// each way a block starts or creates the node.
func TestStartsBeforeInitReadsEveryForm(t *testing.T) {
	for _, c := range []struct {
		block string
		bad   []string
	}{
		{"sudo systemctl enable --now dfs", []string{"sudo systemctl enable --now dfs"}},
		{"sudo dfs init --config c\nsudo systemctl enable --now dfs", nil},
		{"docker run -d \\\n  img:tag", []string{"docker run -d    img:tag"}},
		{"docker run --rm img init --config c\ndocker run -d img start", nil},
		{"dfs start", []string{"dfs start"}},
		{"docker pull img:tag", nil},
		{
			"sudo systemctl enable --now dfs   # then dfs init",
			[]string{"sudo systemctl enable --now dfs   # then dfs init"},
		},
		{"# then dfs start it", nil},
	} {
		if got := startsBeforeInit(c.block); !slices.Equal(got, c.bad) {
			t.Errorf("startsBeforeInit(%q) = %q, want %q", c.block, got, c.bad)
		}
	}
}

// guideLink matches a link to a page of the guide, with its anchor.
var guideLink = regexp.MustCompile(`(docs/guide/[a-z0-9-]+\.md)#([a-z0-9_-]+)`)

// headingSlug is GitHub's anchor for a heading: lower case, punctuation
// dropped, each space a dash.
func headingSlug(h string) string {
	var b strings.Builder

	for _, r := range strings.ToLower(h) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}

	return b.String()
}

// anchors is every heading anchor of a Markdown file, code blocks left out.
func anchors(t *testing.T, path string) map[string]bool {
	t.Helper()

	out := map[string]bool{}
	in := false

	for _, line := range strings.Split(string(readFile(t, path)), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			in = !in

			continue
		}

		if !in && strings.HasPrefix(line, "#") {
			out[headingSlug(strings.TrimSpace(strings.TrimLeft(line, "#")))] = true
		}
	}

	return out
}

// guideLinks returns the guide links of text as page#anchor, checking that
// each names a heading of its page.
func guideLinks(t *testing.T, where, text string) []string {
	t.Helper()

	var links []string

	for _, m := range guideLink.FindAllStringSubmatch(text, -1) {
		links = append(links, m[1]+"#"+m[2])

		if !anchors(t, filepath.Join(repoRoot, m[1]))[m[2]] {
			t.Errorf("%s links %s#%s, which names no heading of that page", where, m[1], m[2])
		}
	}

	return links
}

// TestReleaseNotesGuideLinksResolve holds the release notes to the guide's
// steps: each package block and the Docker block link the section that runs
// dfs init, and each link names a heading that exists.
func TestReleaseNotesGuideLinksResolve(t *testing.T) {
	got := guideLinks(t, goreleaserFile, readGoreleaser(t).Release.Header)
	want := []string{
		"docs/guide/install.md#run-it-under-systemd",
		"docs/guide/install.md#run-it-under-systemd",
		"docs/guide/install.md#run-it-under-systemd",
		"docs/guide/install.md#single-container",
		"docs/guide/install.md#foundationdb-metadata",
	}

	if !slices.Equal(got, want) {
		t.Errorf("%s release header links %q, want %q", goreleaserFile, got, want)
	}
}

// TestInstallScriptPointsToInit refuses an install script whose closing
// lines start the node before dfs init, and holds its link to the guide.
func TestInstallScriptPointsToInit(t *testing.T) {
	text := string(readFile(t, installScript))

	for _, line := range startsBeforeInit(text) {
		t.Errorf("%s: %q starts the node before any dfs init", installScript, line)
	}

	got := guideLinks(t, installScript, text)
	want := []string{"docs/guide/getting-started.md#2-write-the-config-file"}

	if !slices.Equal(got, want) {
		t.Errorf("%s links %q, want %q", installScript, got, want)
	}
}
