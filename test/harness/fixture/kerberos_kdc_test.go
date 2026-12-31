//go:build kerberos

package fixture

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/test/harness/registry"
)

// kdcTestTimeout bounds the whole test: the image's build, the KDC's start
// and every docker call after it.
const kdcTestTimeout = 5 * time.Minute

// buildKDC builds the KDC's image and returns the test's context, which
// kdcTestTimeout bounds. It skips the test off Linux and where docker does not
// answer, and fails it instead of the latter in CI.
func buildKDC(t *testing.T) context.Context {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the fixture's KDC runs on Linux only, on the host's network")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("docker does not answer: %v", err)
		}
		t.Skipf("needs docker, which does not answer here: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), kdcTestTimeout)
	t.Cleanup(cancel)
	image := filepath.Join("..", "..", "smb-conformance", "kdc")
	if out, err := exec.CommandContext(ctx, "docker", "build", "-q", "-t", KDCImage, image).CombinedOutput(); err != nil {
		t.Fatalf("building the KDC's image from %s: %v\n%s", image, err, out)
	}
	return ctx
}

// The fixture's KDC, the real image under real docker: it starts on the
// server's network with the keytab of both of the server's principals,
// cifs/ and nfs/ of the host it is given, as klist reads the keytab back;
// ticket puts {user}'s ticket in the cache kerberosPlaceholders names, owned
// by the user dt runs as, which klist reads; a wrong password gets no ticket
// and fails, so a fixture that cannot get one fails its setup; {user2} gets
// one with the same password; and stop removes the KDC's container. Catches
// the cifs/ principal alone, a cache written where the cell doesn't look or
// that the cell's user can't read, and a kinit failure taken for a ticket.
func TestKDC(t *testing.T) {
	ctx := buildKDC(t)
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	dir := filepath.Join(t.TempDir(), "kdc")
	password := secret()
	const host = "kdc-host.test"
	k, err := startKDC(ctx, dir, host, password, port, out)
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(out, "kdc.log"))
		t.Fatalf("startKDC: %v\nkdc.log:\n%s", err, log)
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			k.stop()
		}
	})
	inKDC := func(argv ...string) string {
		t.Helper()
		got, err := exec.CommandContext(ctx, "docker", append([]string{"exec", k.name}, argv...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s in the KDC: %v\n%s", strings.Join(argv, " "), err, got)
		}
		return string(got)
	}

	keytab := inKDC("klist", "-k", "/keytabs/"+keytabFile)
	for _, p := range principals(host) {
		if !strings.Contains(keytab, p+"@"+Realm) {
			t.Errorf("the keytab holds no %s@%s; klist -k:\n%s", p, Realm, keytab)
		}
	}

	if err := k.ticket(ctx, password+"-wrong"); err == nil {
		t.Errorf("ticket with a wrong password: no error, want kinit's refusal")
	}
	if err := k.ticket(ctx, password); err != nil {
		t.Fatalf("ticket: %v", err)
	}
	cache := strings.TrimPrefix(kerberosPlaceholders(dir)["krb5-ccache"], "FILE:")
	if _, err := os.ReadFile(cache); err != nil {
		t.Errorf("reading {user}'s ticket cache %s as the user dt runs as: %v", cache, err)
	}
	tickets := inKDC("klist", "-c", "FILE:/keytabs/"+filepath.Base(cache))
	if want := "Default principal: " + User + "@" + Realm; !strings.Contains(tickets, want) {
		t.Errorf("klist -c of {user}'s cache:\n%s\nwant %q", tickets, want)
	}

	kinit := exec.CommandContext(ctx, "docker", "exec", "-i", k.name, "kinit", "-c", "FILE:/tmp/user2", User2+"@"+Realm)
	kinit.Stdin = strings.NewReader(password + "\n")
	if got, err := kinit.CombinedOutput(); err != nil {
		t.Errorf("a ticket for %s with {password}: %v\n%s", User2, err, got)
	}

	k.stop()
	stopped = true
	if err := exec.CommandContext(ctx, "docker", "inspect", k.name).Run(); err == nil {
		t.Errorf("the KDC's container %s is still there after stop", k.name)
	}
}

// With Kerberos, {server} is the machine's name where the fixture serves SMB,
// since Samba's client asks for no ticket to an address, and stays the address
// where it serves NFS alone. The keytab holds {server}'s principals either way,
// and in a container that mounts {hosts} the name resolves to the address the
// server listens on, even where the machine gives it a loopback one.
func TestKDCServerName(t *testing.T) {
	ctx := buildKDC(t)
	bin := buildDfs(t)
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		serves string
		f      registry.Fixture
		named  bool
	}{
		{"SMB", registry.Fixture{SMB: registry.SMB{Enabled: true}}, true},
		{"NFS", registry.Fixture{NFS: registry.NFS{Version: "export"}}, false},
	} {
		t.Run(tc.serves, func(t *testing.T) {
			tc.f.Profile, tc.f.Kerberos = "badger", true
			s := startFixture(t, ctx, bin, tc.f)
			vals, want := s.Placeholders(), s.server
			if tc.named {
				want = strings.ToLower(name)
			}
			if vals["server"] != want {
				t.Errorf("{server} = %q, want %q", vals["server"], want)
			}
			in := func(argv ...string) string {
				t.Helper()
				got, err := exec.CommandContext(ctx, "docker", argv...).CombinedOutput()
				if err != nil {
					t.Fatalf("docker %s: %v\n%s", strings.Join(argv, " "), err, got)
				}
				return string(got)
			}
			if keytab := in("exec", s.kdc.name, "klist", "-k", "/keytabs/"+keytabFile); !strings.Contains(keytab, "cifs/"+want+"@"+Realm) {
				t.Errorf("the keytab holds no cifs/%s@%s; klist -k:\n%s", want, Realm, keytab)
			}
			if got := in("run", "--rm", "--network", Network(), "-v", vals["hosts"]+":/etc/hosts", "--entrypoint", "getent", KDCImage, "ahostsv4", want); !strings.HasPrefix(got, s.server+" ") {
				t.Errorf("{server} resolves in a container with {hosts} to\n%swant %s", got, s.server)
			}
		})
	}
}

// A KDC whose port another process listens on exits, startKDC fails, and
// kdc.log says why. Catches the other listener's answer taken for the KDC's.
func TestKDCLogsWhyItExits(t *testing.T) {
	ctx := buildKDC(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	port := l.Addr().(*net.TCPAddr).Port

	out := t.TempDir()
	k, err := startKDC(ctx, filepath.Join(t.TempDir(), "kdc"), "kdc-host.test", secret(), port, out)
	if err == nil {
		k.stop()
		t.Fatalf("startKDC on port %d, which a listener holds: no error, want the KDC's exit", port)
	}
	log, readErr := os.ReadFile(filepath.Join(out, "kdc.log"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if want := "Address already in use"; !strings.Contains(string(log), want) {
		t.Errorf("kdc.log of a KDC whose port is held (startKDC: %v):\n%s\nwant %q", err, log, want)
	}
}
