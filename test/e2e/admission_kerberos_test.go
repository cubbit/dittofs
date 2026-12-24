//go:build e2e && unix

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/test/e2e/framework"
	"github.com/cubbit/dittofs/test/e2e/helpers"
)

// The kernel's NFSv3 client over sec=krb5 against a test realm's KDC, the
// server holding the realm's nfs/ keytab: a mount before the server holds
// the keytab fails and leaves nothing mounted; once it does, a file alice
// creates through the mount is owned by her uid, and a file whose mode
// grants only her group reads, since a ticket proves her and her groups
// come from her record; the same uid over AUTH_SYS, presenting no gid of
// that group, is refused the read, since there the groups are the ones the
// client sends. Catches a ticket served as anonymous, and a Kerberos
// caller's groups taken from the call rather than the record.
//
// decision: root's calls through a sec=krb5 mount, the mount's own FSINFO
// and GETATTR among them, carry rpc.gssd's machine ticket, from the host's
// keytab, which the server maps to a machine and serves as anonymous; the
// share grants everyone read so the mount can be made, and alice's create
// needs her own grant, so a ticket served as anonymous still fails it.
func TestKerberosNFSv3(t *testing.T) {
	s := helpers.Start(t)
	kdc := framework.NewKDCHelper(t, framework.KDCConfig{})
	for _, h := range nfsHosts(t, s.Addr) {
		kdc.AddServicePrincipal(t, "nfs", h)
	}
	if err := kdc.InstallSystemKerberos(t); err != nil {
		framework.SkipOrFailKerberosMount(t, "installing the test realm for rpc.gssd: %v", err)
	}
	t.Cleanup(kdc.RemoveMachineCCache)

	sh := helpers.NewShare(t, "krb")
	helpers.Grant(t, sh, entity.Everyone.ID.String(), helpers.Read)
	sys, err := helpers.MountNFS(t, sh, "3", "sys")
	if err != nil {
		t.Fatalf("mounting %s over NFSv3 with AUTH_SYS: %v", sh.Name, err)
	}
	openRoot(t, sh, sys)

	src := s.Addr + ":/" + sh.Name
	before := mounts(t, src)
	if _, err := helpers.MountNFS(t, sh, "3", "krb5"); err == nil {
		t.Fatalf("mounting %s over NFSv3 sec=krb5 before the server holds a keytab succeeded, want a refusal", sh.Name)
	} else if !strings.Contains(err.Error(), "access denied") {
		framework.SkipOrFailKerberosMount(t, "the sec=krb5 mount with no keytab on the server failed with %v, want the server's refusal (access denied)", err)
	}
	if after := mounts(t, src); after != before {
		t.Fatalf("mounts of %s after the refused sec=krb5 mount: %d, want the %d before it", src, after, before)
	}

	keytab, err := os.ReadFile(kdc.KeytabPath())
	if err != nil {
		t.Fatalf("reading the realm's keytab: %v", err)
	}
	helpers.SetKeytab(t, keytab)
	krb := mountKrb5(t, sh)

	alice, readers, owner := helpers.NewAccount(t, "alice", "", 0), helpers.NewGroup(t, "readers"), helpers.NewAccount(t, "owner", "", 0)
	helpers.Member(t, readers, &alice)
	helpers.Grant(t, sh, alice.ID, helpers.ReadWrite)
	helpers.Grant(t, sh, owner.ID, helpers.ReadWrite)
	kdc.AddPrincipal(t, alice.Name, alice.Password)
	kdc.KinitForNFSUser(t, alice.Name, alice.Password, alice.UID)

	mine := filepath.Join(krb.Path, "alice-made")
	if err := framework.WriteFileAsUID(t, alice.UID, helpers.NoGroup, mine, []byte("alice")); err != nil {
		t.Fatalf("alice creating %s over sec=krb5: %v", mine, err)
	}
	if got := statField(t, alice.UID, "%u", mine); got != alice.UID {
		t.Errorf("the owner of the file alice created over sec=krb5: uid %d, want alice's %d", got, alice.UID)
	}

	// The group-only file, made over AUTH_SYS by owner presenting the
	// readers' gid, which the new file takes as its group.
	const groupOnly = 0o640
	want := []byte("readers only")
	shared := filepath.Join(sys.Path, "readers-only")
	if err := framework.WriteFileAsUID(t, owner.UID, readers.GID, shared, want, readers.GID); err != nil {
		t.Fatalf("owner creating %s over AUTH_SYS: %v", shared, err)
	}
	if err := framework.ChmodAsUID(t, owner.UID, readers.GID, groupOnly, shared); err != nil {
		t.Fatalf("owner setting %s to %o: %v", shared, groupOnly, err)
	}
	if got := statField(t, owner.UID, "%g", shared); got != readers.GID {
		t.Fatalf("the group of %s: gid %d, want the readers' %d", shared, got, readers.GID)
	}

	if got, err := framework.ReadFileAsUID(t, alice.UID, helpers.NoGroup, filepath.Join(krb.Path, "readers-only")); err != nil || !bytes.Equal(got, want) {
		t.Errorf("alice reading the readers' file over sec=krb5: %q, %v; want %q, her record holding the readers", got, err, want)
	}
	if _, err := framework.ReadFileAsUID(t, alice.UID, helpers.NoGroup, shared); err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Errorf("alice's uid reading the readers' file over AUTH_SYS with no readers' gid: %v, want Permission denied", err)
	}
}

// nfsHosts is every name the kernel's client may name the server by in the
// nfs/ principal it asks a ticket for: the names the server's address
// resolves back to, as rpc.gssd looks a server mounted by address up, and
// the host's own name, as rpc.gssd also takes nfs/ of the host's name for
// root's machine ticket.
func nfsHosts(t *testing.T, addr string) []string {
	t.Helper()
	names, err := net.LookupAddr(addr)
	if err != nil {
		framework.SkipOrFailKerberosMount(t, "the server's address %s resolves to no name for its nfs/ principal: %v", addr, err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatalf("the host's name: %v", err)
	}
	var hosts []string
	for _, n := range append(names, host) {
		if n = strings.ToLower(strings.TrimSuffix(n, ".")); !slices.Contains(hosts, n) {
			hosts = append(hosts, n)
		}
	}
	return hosts
}

// mountKrb5 mounts sh over NFSv3 sec=krb5, trying again until the server
// has applied the keytab it was just given, and fails t at the deadline
// with the last refusal.
func mountKrb5(t *testing.T, sh helpers.Share) *framework.Mount {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for {
		m, err := helpers.MountNFS(t, sh, "3", "krb5")
		if err == nil {
			return m
		}
		select {
		case <-ctx.Done():
			t.Fatalf("mounting %s over NFSv3 sec=krb5 once the server holds the keytab: %v", sh.Name, err)
		case <-time.After(time.Second):
		}
	}
}

// statField is the number stat's format field, %u or %g, gives for path,
// stat run as uid.
func statField(t *testing.T, uid uint32, field, path string) uint32 {
	t.Helper()
	out, err := framework.ExecAsUID(t, uid, helpers.NoGroup, "stat", "-c", field, path)
	if err != nil {
		t.Fatalf("stat -c %s %s as uid %d: %v", field, path, uid, err)
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 32)
	if err != nil {
		t.Fatalf("stat -c %s %s answered %q, want a number", field, path, out)
	}
	return uint32(n)
}

// mounts is how many mounts have src as their source.
func mounts(t *testing.T, src string) int {
	t.Helper()
	f, err := os.Open("/proc/self/mounts")
	if err != nil {
		t.Fatalf("reading the mounts: %v", err)
	}
	defer func() { _ = f.Close() }()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) > 0 && fields[0] == src {
			n++
		}
	}
	return n
}
