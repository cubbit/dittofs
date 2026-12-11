package needs

import (
	"cmp"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The machine's own platform is met and the others aren't.
func TestPlatforms(t *testing.T) {
	for need, goos := range platforms {
		if err := Check("", need); (err == nil) != (goos == runtime.GOOS) {
			t.Errorf("%s on %s: %v", need, runtime.GOOS, err)
		}
	}
}

// refusedPort is a port nothing on loopback listens on, and unlike a port a
// test frees, nothing else gets it meanwhile: it's never handed out as a free
// port, and an ordinary user may not bind it.
const refusedPort = "1"

// A port is met while it's free, and unmet once something listens on it, on
// every address or on loopback alone. The port is the first one met from
// 1024, below those a system hands out as free ports, so nothing else takes
// it between the test freeing it and the check binding it.
func TestPort(t *testing.T) {
	p := 1024
	for ; Check("", "port:"+strconv.Itoa(p)) != nil; p++ {
		if p == 32767 {
			t.Fatal("no port from 1024 to 32767 is met")
		}
	}
	port := strconv.Itoa(p)
	for _, addr := range []string{":", "127.0.0.1:"} {
		l, err := net.Listen("tcp", addr+port)
		if err != nil {
			t.Fatal(err)
		}
		if err := Check("", "port:"+port); err == nil {
			t.Errorf("a port in use on %s is met", addr+port)
		}
		_ = l.Close()
		if err := Check("", "port:"+port); err != nil {
			t.Errorf("a free port: %v", err)
		}
	}
}

// A port this user may not bind is met while nothing on loopback accepts a
// connection on it, and unmet once something does.
func TestPortNotBindable(t *testing.T) {
	realListen := listen
	t.Cleanup(func() { listen = realListen })
	listen = func(string, string) (net.Listener, error) { return nil, fmt.Errorf("bind: %w", os.ErrPermission) }
	l, err := realListen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	if err := Check("", "port:"+port); err == nil {
		t.Error("a port something accepts on is met")
	}
	if err := Check("", "port:"+refusedPort); err != nil {
		t.Errorf("a port nothing accepts on: %v", err)
	}
}

// A tool missing from the PATH is unmet, with the program it looked for.
func TestToolNotFound(t *testing.T) {
	if tools["kerberos"][runtime.GOOS] == "" {
		t.Skip("no kerberos tool on this platform")
	}
	t.Setenv("PATH", t.TempDir())
	if err := Check("", "kerberos"); err == nil || !strings.Contains(err.Error(), "kinit") {
		t.Errorf("got %v", err)
	}
}

// The machine's own podman runs the scenarios from 5.6 on, compared as
// numbers. An older one, or none, leaves the need met only where docker
// runs, in podman's own image, and unmet with the reason otherwise. A podman
// that fails leaves it unmet even with docker, never met in the image.
func TestPodman(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake podman and docker are sh scripts")
	}
	const failed = "podman info --format {{.Version.Version}}: exit status 1"
	for _, c := range []struct {
		podman string // the version the fake podman reports, or "fail"; none when empty
		docker bool
		image  bool   // met in podman's image
		need   string // the need's error, "" for none
	}{
		{podman: "5.6.0"},
		{podman: "5.10.1"},
		{podman: "6.0.0"},
		{podman: "5.6.0", docker: true},
		{podman: "5.5.2", need: "podman 5.5.2: the scenarios need 5.6 or later"},
		{podman: "4.9.3", need: "podman 4.9.3: the scenarios need 5.6 or later"},
		{podman: "4.9.3", docker: true, image: true},
		{podman: "fail", need: failed},
		{podman: "fail", docker: true, need: failed},
		{need: "podman not found"},
		{docker: true, image: true},
	} {
		bin := t.TempDir()
		t.Setenv("PATH", bin)
		switch c.podman {
		case "":
		case "fail":
			writeScript(t, filepath.Join(bin, "podman"), "exit 1")
		default:
			writeScript(t, filepath.Join(bin, "podman"), `[ "$*" = "info --format {{.Version.Version}}" ] && echo `+c.podman)
		}
		if c.docker {
			writeScript(t, filepath.Join(bin, "docker"), `[ "$*" = info ]`)
		}
		errText := func(err error) string {
			if err == nil {
				return ""
			}
			return err.Error()
		}
		if image, err := Podman(); image != c.image || errText(err) != c.need {
			t.Errorf("podman %q, docker %t: Podman %t, %q, want %t, %q", c.podman, c.docker, image, errText(err), c.image, c.need)
		}
		if got := errText(Check("", "podman")); got != c.need {
			t.Errorf("podman %q, docker %t: Check %q, want %q", c.podman, c.docker, got, c.need)
		}
	}
}

// writeScript writes an sh script that runs body.
func writeScript(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(name, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Needs dt can't meet or check yet are unmet, never met.
func TestUnmetUntilChecked(t *testing.T) {
	for _, n := range []string{"host:dedicated", "cloud:aws", "disk:999999"} {
		if Check("", n) == nil {
			t.Errorf("%s is met", n)
		}
	}
}

// A service is met when the variables its tests read are set and its address
// answers, and its variables pass to a command dt runs as root.
func TestServices(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	t.Setenv("LOCALSTACK_ENDPOINT", "http://127.0.0.1:4566")
	t.Setenv("DITTOFS_TEST_KMIP_ENDPOINT", "127.0.0.1:"+port)
	for enabled, want := range map[string]string{
		"1": "",
		"":  "DITTOFS_TEST_KMIP isn't 1",
	} {
		t.Setenv("DITTOFS_TEST_KMIP", enabled)
		if err := Check("", "service:kmip"); (err == nil) != (want == "") || err != nil && err.Error() != want {
			t.Errorf("service:kmip with DITTOFS_TEST_KMIP=%q: %v, want %q", enabled, err, want)
		}
	}
	t.Setenv("DITTOFS_TEST_KMIP", "1")
	env := ServiceEnv("", []string{"linux", "service:kmip"})
	if !slices.Contains(env, "DITTOFS_TEST_KMIP_ENDPOINT=127.0.0.1:"+port) || slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "LOCALSTACK") }) {
		t.Errorf("service env %q: want KMIP's variables only", env)
	}
	t.Setenv("DITTOFS_TEST_KMIP_ENDPOINT", "127.0.0.1:"+refusedPort)
	if err := Check("", "service:kmip"); err == nil || !strings.Contains(err.Error(), "nothing answers") {
		t.Errorf("nothing listening: %v", err)
	}
}

// service:localstack is met only when Localstack's own health check says its
// S3 and KMS are up, as dt services waits for when it starts Localstack. A port that
// takes a connection isn't enough: dtc forwards Localstack's port, and its
// forwarder accepts a connection whether or not Localstack runs.
func TestLocalstackHealth(t *testing.T) {
	health := func(body string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/_localstack/health" {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	refused := "http://127.0.0.1:" + refusedPort
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)
	for _, c := range []struct{ name, endpoint, want string }{
		{"S3 running", health(`{"services": {"s3": "running", "kms": "running", "sqs": "disabled"}}`), ""},
		{"S3 available", health(`{"services": {"s3": "available", "kms": "available"}}`) + "/", ""},
		{"S3 off", health(`{"services": {"s3": "disabled", "kms": "running"}}`), `says S3 is "disabled", not available or running`},
		{"KMS missing", health(`{"services": {"s3": "running"}}`), `says KMS is "", not available or running`},
		{"another HTTP server", other.URL, "answered 404, not with Localstack's health"},
		{"nothing listening", refused, "nothing answers at " + refused + "/_localstack/health"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("LOCALSTACK_ENDPOINT", c.endpoint)
			err := Check("", "service:localstack")
			if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

// LocalStack's HTTPS endpoint is a need of its own: set alone it reaches the
// cell, which the plain need's variables leave out, and no other LOCALSTACK_
// variable does; and an HTTPS endpoint that nothing answers at leaves the
// need unmet.
func TestLocalstackHTTPSEndpoint(t *testing.T) {
	t.Setenv("LOCALSTACK_ENDPOINT", "")
	t.Setenv("LOCALSTACK_HTTPS_ENDPOINT", "https://127.0.0.1:"+refusedPort)
	t.Setenv("LOCALSTACK_AUTH_TOKEN", "secret")
	if env, want := ServiceEnv("", []string{"service:localstack-https"}), []string{"LOCALSTACK_HTTPS_ENDPOINT=https://127.0.0.1:" + refusedPort}; !slices.Equal(env, want) {
		t.Errorf("service:localstack-https env %q, want %q", env, want)
	}
	if env, want := ServiceEnv("", []string{"service:localstack"}), []string{"LOCALSTACK_ENDPOINT=http://127.0.0.1:4566"}; !slices.Equal(env, want) {
		t.Errorf("service:localstack env %q, want %q", env, want)
	}
	if err := Check("", "service:localstack-https"); err == nil || !strings.Contains(err.Error(), "nothing answers at 127.0.0.1:"+refusedPort) {
		t.Errorf("service:localstack-https with its endpoint refused: %v, want nothing answers at it", err)
	}
}

// With its address unset, a service falls back to the local service's values,
// as dt services starts it: written here for localstack, read
// from the file it writes for KMIP. None of them is dialled here but KMIP's,
// which points at a listener of the test's own.
func TestServiceFallback(t *testing.T) {
	for _, k := range []string{"LOCALSTACK_ENDPOINT", "LOCALSTACK_HTTPS_ENDPOINT", "DITTOFS_TEST_KMIP", "DITTOFS_TEST_KMIP_ENDPOINT"} {
		t.Setenv(k, "")
	}
	root := t.TempDir()
	if got, _ := serviceVars(root, "localstack"); !slices.Equal(got, []string{"LOCALSTACK_ENDPOINT=http://127.0.0.1:4566"}) {
		t.Errorf("localstack: %q", got)
	}
	if got, _ := serviceVars(root, "localstack-https"); !slices.Equal(got, []string{"LOCALSTACK_HTTPS_ENDPOINT=https://localhost.localstack.cloud:4566"}) {
		t.Errorf("localstack-https: %q", got)
	}
	if err := Check(root, "service:kmip"); err == nil || !strings.Contains(err.Error(), "test/harness/state/kmip.env") {
		t.Errorf("kmip without its file: %v", err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	file := filepath.Join(root, "test/harness/state/kmip.env")
	lines := "DITTOFS_TEST_KMIP=1\nDITTOFS_TEST_KMIP_ENDPOINT=" + l.Addr().String() + "\nDITTOFS_TEST_KMIP_CA=/certs/ca.pem\n"
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Check(root, "service:kmip"); err != nil {
		t.Errorf("kmip from its file: %v", err)
	}
	if got := ServiceEnv(root, []string{"service:kmip"}); len(got) != 3 || got[2] != "DITTOFS_TEST_KMIP_CA=/certs/ca.pem" {
		t.Errorf("kmip's variables: %q", got)
	}
}

// A tool's hint names the program its check looks for, with a Debian and
// Ubuntu package only on the platform that uses those. With no program here,
// it names the platforms that have one, and dtc only when its image has the
// tool. A service is started with dt services. Fake tools check each rule on
// every platform.
func TestHint(t *testing.T) {
	elsewhere := map[string]string{"darwin": "x", "linux": "x", "windows": "x"}
	delete(elsewhere, runtime.GOOS)
	tools["elsewhere"] = elsewhere
	tools["here"] = map[string]string{runtime.GOOS: "prog"}
	debian["here"] = "pkg"
	t.Cleanup(func() {
		delete(tools, "elsewhere")
		delete(tools, "here")
		delete(debian, "here")
		delete(inDtc, "elsewhere")
	})
	others := map[string]string{"darwin": "run it on Linux or Windows", "linux": "run it on macOS or Windows", "windows": "run it on macOS or Linux"}[runtime.GOOS]
	install := map[bool]string{true: "install prog (Debian and Ubuntu: pkg)", false: "install prog"}[runtime.GOOS == "linux"]
	for need, want := range map[string]string{"elsewhere": others, "here": install, "linux": "run it on Linux, or in dtc", "service:kmip": "dt services up kmip"} {
		if got := Hint(need); got != want {
			t.Errorf("%s: %q, want %q", need, got, want)
		}
	}
	inDtc["elsewhere"] = true
	if got := Hint("elsewhere"); got != others+", or in dtc" {
		t.Errorf("elsewhere, in dtc: %q", got)
	}
}

// The tools the hints place in dtc are the ones whose packages its image
// installs.
func TestInDtc(t *testing.T) {
	data, err := os.ReadFile("../docker/dev.Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(string(data))
	for need, bins := range tools {
		if pkg := cmp.Or(debian[need], bins["linux"]); pkg != "" && slices.Contains(words, pkg) != inDtc[need] {
			t.Errorf("%s: package %s in the image %t, in dtc %t", need, pkg, slices.Contains(words, pkg), inDtc[need])
		}
	}
}

// A program the AD-DC tests skip without is one a need of their cell looks for
// on Linux, where the cell runs, so a runner without it fails the cell under
// --ci instead of the test skipping.
func TestADDCNeedsWhatItsTestsRun(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "suites.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		Suites map[string]struct {
			Options map[string]struct{ Needs []string }
		}
	}
	if err := yaml.Unmarshal(data, &reg); err != nil {
		t.Fatal(err)
	}
	cell := reg.Suites["integration"].Options["ad-dc"].Needs
	srcs, err := filepath.Glob(filepath.Join("..", "..", "integration", "ad-dc", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	lookPath := regexp.MustCompile(`exec\.LookPath\("([^"]+)"\)`)
	var progs []string
	for _, src := range srcs {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range lookPath.FindAllStringSubmatch(string(data), -1) {
			progs = append(progs, m[1])
		}
	}
	if len(progs) == 0 {
		t.Fatal("no AD-DC test looks for a program")
	}
	for _, p := range progs {
		if !slices.ContainsFunc(cell, func(n string) bool { return n == p || tools[n]["linux"] == p }) {
			t.Errorf("an AD-DC test skips without %s, which no need of integration/ad-dc, %v, looks for", p, cell)
		}
	}
}

// credentials are the names Environ must withhold, written out here rather
// than read from the package, so a name dropped from its list fails the tests.
var credentials = []string{"LOCALSTACK_AUTH_TOKEN", "LOCALSTACK_API_KEY"}

// withheldIn names each entry of env whose value is the one the tests give a
// credential, or whose name is a credential's in any case.
func withheldIn(env []string) []string {
	var got []string
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if value == "withheld" || slices.ContainsFunc(credentials, func(c string) bool { return strings.EqualFold(name, c) }) {
			got = append(got, name)
		}
	}
	return got
}

// Environ leaves out each credential in any case, as Windows reads
// environment names, and keeps the variables beside them, a longer name with
// a credential's as its prefix among them.
func TestEnvironWithholdsCredentials(t *testing.T) {
	for _, k := range append(credentials, "Localstack_Api_Key") {
		t.Setenv(k, "withheld")
	}
	t.Setenv("LOCALSTACK_ENDPOINT", "http://127.0.0.1:4566")
	t.Setenv("LOCALSTACK_API_KEYS", "kept")
	env := Environ()
	if got := withheldIn(env); len(got) != 0 {
		t.Errorf("Environ passes on %q, want every credential withheld", got)
	}
	for _, kv := range []string{"LOCALSTACK_ENDPOINT=http://127.0.0.1:4566", "LOCALSTACK_API_KEYS=kept"} {
		if !slices.Contains(env, kv) {
			t.Errorf("Environ lacks %s, want it kept", kv)
		}
	}
}

// A process Command starts gets an environment of its own, Environ's, never
// dt's whole one, so no credential reaches it.
func TestCommandWithholdsCredentials(t *testing.T) {
	for _, k := range credentials {
		t.Setenv(k, "withheld")
	}
	env := Command(t.Context(), "true").Env
	if env == nil {
		t.Fatal("Command's Env is nil, want Environ's: a nil Env inherits dt's whole environment")
	}
	if got := withheldIn(env); len(got) != 0 {
		t.Errorf("Command passes on %q, want every credential withheld", got)
	}
}

// No service passes a credential on to a cell, and each still passes its own
// address on: with every service's address set, so its variables come from
// dt's environment, and every credential set, each service's variables hold
// its address and no credential. No prefix may cover a credential's name
// either, in any case, so a prefix widened to take one in fails here even
// while serviceVars reads the filtered environment.
func TestServicesExportNoWithheldCredential(t *testing.T) {
	for name, s := range services {
		for _, p := range s.prefixes {
			for _, c := range credentials {
				if strings.HasPrefix(strings.ToUpper(c+"="), strings.ToUpper(p)) {
					t.Errorf("service %s's prefix %q covers the credential %s, want no credential covered", name, p, c)
				}
			}
		}
	}
	for _, k := range credentials {
		t.Setenv(k, "withheld")
	}
	for _, s := range services {
		t.Setenv(s.address, "127.0.0.1:"+refusedPort)
	}
	for name, s := range services {
		env := ServiceEnv(t.TempDir(), []string{"service:" + name})
		if want := s.address + "=127.0.0.1:" + refusedPort; !slices.Contains(env, want) {
			t.Errorf("service %s passes on %q, want %s among them", name, env, want)
		}
		// The check at the consumer: the prefixes above and Environ's own
		// tests cover each way in, and this holds what a cell receives.
		if got := withheldIn(env); len(got) != 0 {
			t.Errorf("service %s passes on %q, want no credential", name, got)
		}
	}
}
