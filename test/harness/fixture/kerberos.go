package fixture

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cubbit/dittofs/test/harness/needs"
)

// Realm is {realm}, the realm of a fixture's KDC.
const Realm = "DITTOFS.TEST"

// KDCImage is the image a fixture's KDC runs, which dt builds from
// test/smb-conformance/kdc before the fixture starts.
const KDCImage = "dittofs-dt-kdc"

// kdc is a fixture's KDC: a container on the server's network that holds the
// server's principals, and {user}'s and {user2}'s, with {password}.
type kdc struct {
	name   string // the container's
	dir    string // where it writes the server's keytab, krb5.conf and {user}'s ticket cache
	client *exec.Cmd
	log    *os.File
	exited chan struct{} // closed once the docker client has exited
	err    error         // how it exited, once exited is closed
}

// principals are the server's principals for host, without their realm: an
// SMB client asks for a ticket to cifs/ and the name it connects to, an NFS
// client to nfs/ and that name.
func principals(host string) []string { return []string{"cifs/" + host, "nfs/" + host} }

// The files the KDC writes into its directory: the server's keytab, the
// realm's krb5.conf and, once ticket has run, {user}'s ticket cache.
const (
	keytabFile = "dittofs.keytab"
	krb5Conf   = "krb5.conf"
	ccacheFile = "user.ccache"
)

// hostsFile, beside them, is an /etc/hosts for a tool's container.
const hostsFile = "hosts"

// hosts is that file for a server named name at address. The machine's own may
// give its name a loopback address, where no adapter listens. The server comes
// first, since a machine may be named localhost.
func hosts(address, name string) []byte {
	return []byte(address + " " + name + "\n127.0.0.1 localhost\n")
}

// kerberosPlaceholders are what a Kerberos fixture whose KDC writes into dir
// gives a cell's commands: {realm}, {krb5-conf}, and {krb5-ccache}, the
// ticket cache holding {user}'s ticket, as KRB5CCNAME takes it; and {hosts}, an
// /etc/hosts where {server} is the server's address.
func kerberosPlaceholders(dir string) map[string]string {
	return map[string]string{"realm": Realm, "krb5-conf": filepath.Join(dir, krb5Conf), "krb5-ccache": "FILE:" + filepath.Join(dir, ccacheFile),
		"hosts": filepath.Join(dir, hostsFile)}
}

// kdcReady is what krb5kdc logs once it has bound its port, on every address
// for TCP and UDP. The image's kdc.conf sends its log to the container's output.
const kdcReady = "commencing operation"

// startKDC starts a KDC for the server named host on port, its output in
// out/kdc.log, and waits until it logs kdcReady, which it does once it has
// written the keytab of the server's principals into dir and added {user}:
// starting the KDC is its entrypoint's last step. A dial would not do: another
// process that holds the port answers it too.
func startKDC(ctx context.Context, dir, host, password string, port int, out string) (*kdc, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	log, err := os.Create(filepath.Join(out, "kdc.log"))
	if err != nil {
		return nil, err
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	k := &kdc{name: "dt-kdc-" + hex.EncodeToString(b), dir: dir, log: log, exited: make(chan struct{})}
	// decision: -e names USER_PASSWORD without its value, which docker takes
	// from its own environment, so {password} stays off the command line.
	k.client = needs.Command(context.Background(), "docker", "run", "--rm", "--name", k.name, "--network", Network(), "-v", dir+":/keytabs",
		"-e", "KRB5_REALM="+Realm, "-e", "KDC_HOST=127.0.0.1", "-e", "KDC_PORT="+strconv.Itoa(port),
		"-e", "DITTOFS_SPN="+strings.Join(principals(host), " "), "-e", "DITTOFS_UID="+strconv.Itoa(os.Getuid()), "-e", "DITTOFS_GID="+strconv.Itoa(os.Getgid()),
		"-e", "USER_PRINCIPAL="+User+" "+User2, "-e", "USER_PASSWORD", KDCImage)
	k.client.Env = append(k.client.Env, "USER_PASSWORD="+password)
	k.client.Stdout, k.client.Stderr = k.log, k.log
	if err := k.client.Start(); err != nil {
		_ = k.log.Close()
		return nil, err
	}
	go func() {
		k.err = k.client.Wait()
		close(k.exited)
	}()
	for {
		if b, err := os.ReadFile(k.log.Name()); err == nil && bytes.Contains(b, []byte(kdcReady)) {
			return k, nil
		}
		select {
		case <-k.exited:
			_ = k.log.Close()
			return nil, fmt.Errorf("the KDC exited before it was ready (%v); its output is kdc.log in the cell's results", k.err)
		case <-ctx.Done():
			k.stop()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ticket gets {user}'s ticket with password into the ticket cache
// kerberosPlaceholders names, through kinit in the KDC's container, which
// reads the password on its standard input, and gives the cache to the user
// dt runs as. It fails unless the cache is there afterwards, so a fixture
// whose user has no ticket fails its setup rather than running its cell
// without one.
func (k *kdc) ticket(ctx context.Context, password string) error {
	// decision: kinit runs in the KDC's container, which has it, rather than
	// on the host, which need not.
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	cmd := needs.Command(ctx, "docker", "exec", "-i", k.name, "sh", "-c", `kinit -c "FILE:/keytabs/$1" "$2" && chown "$3" "/keytabs/$1"`,
		"kinit", ccacheFile, User+"@"+Realm, owner)
	cmd.Stdin = strings.NewReader(password + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("kinit %s@%s in the KDC: %w: %s", User, Realm, err, strings.TrimSpace(string(out)))
	}
	if _, err := os.Stat(filepath.Join(k.dir, ccacheFile)); err != nil {
		return fmt.Errorf("kinit %s@%s left no ticket cache: %w", User, Realm, err)
	}
	return nil
}

// stop removes the KDC's container, which killing its docker client would
// leave running, and waits stopGrace for the client to exit before it kills
// it. Removing the container has a minute of its own.
//
// ponytail: a KDC whose dt was killed keeps running until it is removed by
// hand, by its name dt-kdc-*, as does one whose container docker created
// after the removal. Have dt remove such a KDC before it starts the next if
// that shows up.
func (k *kdc) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = needs.Command(ctx, "docker", "rm", "-f", k.name).Run()
	select {
	case <-k.exited:
	case <-time.After(stopGrace):
		_ = k.client.Process.Kill()
		<-k.exited
	}
	_ = k.log.Close()
}
