package s3fault

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// LocalStack, with its endpoint unset, fails under CI and skips outside it,
// naming the variable either way. Each case runs this test's own binary, so
// the verdict read is the one go test prints for the real testing.T.
func TestLocalStackUnset(t *testing.T) {
	if os.Getenv("S3FAULT_CHILD") == "1" {
		LocalStack(t)
		t.Fatal("LocalStack returned with LOCALSTACK_HTTPS_ENDPOINT unset")
	}
	for _, c := range []struct{ ci, want string }{
		{"true", "--- FAIL: TestLocalStackUnset"},
		{"", "--- SKIP: TestLocalStackUnset"},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLocalStackUnset$", "-test.v")
		cmd.Env = append(os.Environ(), "S3FAULT_CHILD=1", "LOCALSTACK_HTTPS_ENDPOINT=", "CI="+c.ci)
		out, _ := cmd.CombinedOutput()
		if !strings.Contains(string(out), c.want) || !strings.Contains(string(out), "LOCALSTACK_HTTPS_ENDPOINT isn't set") {
			t.Errorf("CI=%q: output %q, want %q naming LOCALSTACK_HTTPS_ENDPOINT", c.ci, out, c.want)
		}
	}
}

// An https endpoint is dialled at its port, or at 443 when it names none, as
// the need check reads it.
func TestDialAddress(t *testing.T) {
	for endpoint, want := range map[string]string{
		"https://localhost.localstack.cloud:4566": "localhost.localstack.cloud:4566",
		"https://127.0.0.1":                       "127.0.0.1:443",
		"https://[::1]":                           "[::1]:443",
	} {
		u, err := url.Parse(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		if got := dialAddress(u); got != want {
			t.Errorf("dialAddress(%s) = %q, want %q", endpoint, got, want)
		}
	}
}

// Every transport LocalStack returns reaches the endpoint through the address
// its first handshake reached, trusting the certificate served there, and
// dials no other address.
func TestLocalStackPinsTheProbedAddress(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(srv.Close)
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(other.Close)
	t.Setenv("LOCALSTACK_HTTPS_ENDPOINT", srv.URL)

	_, transport := LocalStack(t)
	tr := transport()
	t.Cleanup(tr.CloseIdleConnections)

	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	if err != nil {
		t.Fatalf("GET %s through LocalStack's transport: %v, want it served", srv.URL, err)
	}
	_ = resp.Body.Close()

	if tr.DialContext == nil {
		t.Fatal("LocalStack's transport has no DialContext, want one pinned to the probed address")
	}
	if conn, err := tr.DialContext(t.Context(), "tcp", other.Listener.Addr().String()); err == nil {
		_ = conn.Close()
		t.Errorf("DialContext of %s, another address: connected, want it refused", other.Listener.Addr())
	}

	// A name no resolver answers still reaches the probed peer: the dial
	// never resolves it again.
	peer := srv.Listener.Addr().String()
	conn, err := pinnedDial("pinned.invalid:4566", peer)(t.Context(), "tcp", "pinned.invalid:4566")
	if err != nil {
		t.Fatalf("pinned dial of pinned.invalid:4566: %v, want a connection to %s", err, peer)
	}
	if got := conn.RemoteAddr().String(); got != peer {
		t.Errorf("pinned dial of pinned.invalid:4566 reached %s, want %s", got, peer)
	}
	_ = conn.Close()

	// A host name matches in any case, as DNS names do.
	conn, err = pinnedDial("Pinned.Invalid:4566", peer)(t.Context(), "tcp", "pinned.invalid:4566")
	if err != nil {
		t.Fatalf("pinned dial of pinned.invalid:4566 for Pinned.Invalid:4566: %v, want a connection to %s", err, peer)
	}
	_ = conn.Close()
}
