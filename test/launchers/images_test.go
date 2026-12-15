package launchers

// The three images and the systemd unit never initialise a node on their own:
// a store volume that is unbound, mistyped or mounted late must refuse the
// start, not be formatted fresh inside the container layer and lost at
// `docker run --rm`. Every test reads the files as shipped.

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	unitFile     = "../../scripts/packaging/dfs.service"
	healthTarget = "https://localhost:8080/health/live"
)

// theImages lists the three Dockerfiles that run the server.
func theImages() []string {
	return []string{
		"../../Dockerfile",
		"../../Dockerfile.goreleaser",
		"../../Dockerfile.prebuilt",
	}
}

// theVolumes is the five volumes every image declares.
func theVolumes() []string {
	return []string{"/data/metadata", "/data/blocks", "/data/cache", "/data/state", "/config"}
}

// initSpelling matches the two ways a file can start a node on its own: the
// init command as a word, and the start option RFC 13 §2.2 forbids
// switching on by default.
var initSpelling = regexp.MustCompile(`(^|[\s"'\[,;&])init([\s"'\],;&]|$)|--initialise-if-empty`)

// pairSpelling matches a RUN that could put a certificate or key in the image:
// a tool that makes, fetches or copies one, or a file named like one.
var pairSpelling = regexp.MustCompile(
	`\b(openssl|wget|curl|tee|cp|mv|install)\b|\.(pem|crt|key|cert)\b`)

// pairReason says why a RUN's text could put a certificate or key in the image,
// or "" when it cannot. A heredoc is refused as a whole: instructions() joins
// only backslash continuations, so its body is never read as part of the RUN.
func pairReason(args string) string {
	if strings.Contains(args, "<<") {
		return "a heredoc, whose body this check does not read"
	}

	return pairSpelling.FindString(args)
}

// instruction is one logical Dockerfile line: its keyword in upper case and
// the rest of the line, continuations joined.
type instruction struct {
	keyword string
	args    string
}

// instructions returns the logical lines of a Dockerfile, without comments
// and blank lines, backslash continuations joined into one.
func instructions(t *testing.T, path string) []instruction {
	t.Helper()

	var out []instruction

	var pending string

	for _, line := range strings.Split(string(readFile(t, path)), "\n") {
		trimmed := strings.TrimSpace(line)
		if pending == "" && (trimmed == "" || strings.HasPrefix(trimmed, "#")) {
			continue
		}

		if strings.HasSuffix(trimmed, `\`) {
			pending += strings.TrimSuffix(trimmed, `\`) + " "

			continue
		}

		full := strings.TrimSpace(pending + trimmed)
		pending = ""

		keyword, args, _ := strings.Cut(full, " ")
		out = append(out, instruction{strings.ToUpper(keyword), strings.TrimSpace(args)})
	}

	return out
}

// execForm decodes an exec-form argument list such as ["start", "--config"].
func execForm(t *testing.T, path string, in instruction) []string {
	t.Helper()

	var argv []string
	if err := json.Unmarshal([]byte(in.args), &argv); err != nil {
		t.Errorf("%s: %s %q is not an exec-form list: %v", path, in.keyword, in.args, err)
	}

	return argv
}

// only returns the instructions of one keyword, in file order.
func only(all []instruction, keyword string) []instruction {
	var out []instruction

	for _, in := range all {
		if in.keyword == keyword {
			out = append(out, in)
		}
	}

	return out
}

// TestImagesStartNeverInit pins each image to `/app/dfs start --config
// /config/config.yaml`, and refuses `init` and --initialise-if-empty in every
// instruction. An image that formatted a store when its volume did not mount
// would lose every byte written at the container's removal.
func TestImagesStartNeverInit(t *testing.T) {
	wantCmd := []string{"start", "--config", "/config/config.yaml"}

	for _, path := range theImages() {
		all := instructions(t, path)

		entry := only(all, "ENTRYPOINT")
		if len(entry) != 1 {
			t.Errorf("%s has %d ENTRYPOINT lines, want 1", path, len(entry))
		} else if got := execForm(t, path, entry[0]); !slices.Equal(got, []string{"/app/dfs"}) {
			t.Errorf("%s ENTRYPOINT is %q, want [\"/app/dfs\"]", path, got)
		}

		cmd := only(all, "CMD")
		if len(cmd) != 1 {
			t.Errorf("%s has %d CMD lines, want 1", path, len(cmd))
		} else if got := execForm(t, path, cmd[0]); !slices.Equal(got, wantCmd) {
			t.Errorf("%s CMD is %q, want %q", path, got, wantCmd)
		}

		for _, in := range all {
			if initSpelling.MatchString(in.args) {
				t.Errorf("%s: %s %q initialises the node on its own", path, in.keyword, in.args)
			}
		}
	}
}

// TestImagesDeclareFiveVolumes pins the VOLUME set to the five paths, in any
// order: a store path left out of it would be written to the container layer.
func TestImagesDeclareFiveVolumes(t *testing.T) {
	for _, path := range theImages() {
		var declared []string

		for _, in := range only(instructions(t, path), "VOLUME") {
			declared = append(declared, execForm(t, path, in)...)
		}

		slices.Sort(declared)

		want := slices.Sorted(slices.Values(theVolumes()))
		if !slices.Equal(declared, want) {
			t.Errorf("%s declares volumes %q, want %q", path, declared, want)
		}
	}
}

// TestImagesHealthcheckLiveOverHTTPS pins the probe: the API answers TLS on
// every address but loopback, so a plain http probe reports unhealthy on a
// node that is serving.
func TestImagesHealthcheckLiveOverHTTPS(t *testing.T) {
	for _, path := range theImages() {
		checks := only(instructions(t, path), "HEALTHCHECK")
		if len(checks) != 1 {
			t.Errorf("%s has %d HEALTHCHECK lines, want 1", path, len(checks))

			continue
		}

		args := checks[0].args
		if !strings.HasSuffix(args, " "+healthTarget+" || exit 1") ||
			!strings.Contains(args, "CMD wget ") ||
			!strings.Contains(args, " --spider ") {
			t.Errorf(
				"%s HEALTHCHECK %q is not a wget --spider request to %s",
				path,
				args,
				healthTarget,
			)
		}
	}
}

// TestImagesShipNoCertOrKey refuses a certificate or key in the image: the
// final stage copies only the binary to /app/dfs, and no RUN makes, fetches
// or writes a certificate or key. The operator mounts the pair, as for every
// bootstrap fact.
func TestImagesShipNoCertOrKey(t *testing.T) {
	for _, path := range theImages() {
		all := instructions(t, path)
		last := 0

		for i, in := range all {
			if in.keyword == "FROM" {
				last = i
			}
		}

		for _, in := range all[last:] {
			switch in.keyword {
			case "COPY", "ADD":
				fields := strings.Fields(in.args)
				if len(fields) < 2 {
					t.Errorf("%s: %s %q names no source and destination", path, in.keyword, in.args)

					continue
				}

				if dest := fields[len(fields)-1]; dest != "/app/dfs" {
					t.Errorf(
						"%s: %s %q copies to %s, want only the binary at /app/dfs",
						path,
						in.keyword,
						in.args,
						dest,
					)
				}
			case "RUN":
				if why := pairReason(in.args); why != "" {
					t.Errorf(
						"%s: RUN %q makes or fetches a certificate or key (matched %q)",
						path,
						in.args,
						why,
					)
				}
			}
		}
	}
}

// TestUnitStartsAndNeverInits pins the unit's ExecStart to `dfs start` in the
// folder the dfs package installs to, and refuses any Exec line that calls
// init: initialisation is an explicit step before the unit is enabled.
func TestUnitStartsAndNeverInits(t *testing.T) {
	var starts []string

	unitStart := "ExecStart=" + packageBindir(t, "dfs") + "/dfs start"

	for _, line := range strings.Split(string(readFile(t, unitFile)), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Exec") {
			continue
		}

		if strings.HasPrefix(line, "ExecStart=") {
			starts = append(starts, line)
		}

		if initSpelling.MatchString(strings.TrimPrefix(line, strings.SplitN(line, "=", 2)[0]+"=")) {
			t.Errorf("%s: %q initialises the node", unitFile, line)
		}
	}

	if !slices.Equal(starts, []string{unitStart}) {
		t.Errorf("%s ExecStart lines are %q, want [%q]", unitFile, starts, unitStart)
	}
}

func TestPairReasonRefusesHeredocAndNamesTheTool(t *testing.T) {
	if pairReason("<<EOF") == "" {
		t.Error("pairReason let a heredoc through")
	}

	if got := pairReason("install -d /app"); got != "install" {
		t.Errorf("pairReason named %q, want install", got)
	}

	if got := pairReason("chmod 0755 /app/dfs"); got != "" {
		t.Errorf("pairReason refused a harmless RUN: %q", got)
	}
}

func TestInitSpellingCatchesShellForms(t *testing.T) {
	for _, s := range []string{`sh -c '/app/dfs init'`, `/app/dfs init;true`, `dfs init && x`, `["init"]`} {
		if !initSpelling.MatchString(s) {
			t.Errorf("initSpelling missed %q", s)
		}
	}
}
