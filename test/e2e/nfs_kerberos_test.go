//go:build e2e && unix

package e2e

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/test/e2e/framework"
	"github.com/cubbit/dittofs/test/e2e/helpers"
)

// What a Kerberos row reads in a capture: the AUTH_SYS and RPCSEC_GSS
// flavours (RFC 5531, RFC 2203), RPCSEC_GSS's privacy service (RFC 2203
// section 5.3.1), and the SECINFO operation (RFC 8881 section 18.29).
const (
	authSys    = 1
	authGSS    = 6
	gssPrivacy = 3
	opSecinfo  = 33
)

// The kernel's NFSv4.1 client over sec=krb5, krb5i and krb5p, against a test
// realm's KDC, the server holding the realm's keytab: a file alice creates
// through each mount is owned by her uid, as the share grants her alone
// read-write and everyone else read. The krb5p mount's write and read of a
// file are captured: calls under RPCSEC_GSS's privacy service are there,
// no NFS operation decodes from any of them or their replies, and the bytes
// written are nowhere in the capture. Catches a mount acting as anonymous,
// and krb5p sent as integrity or in clear.
//
// decision: RFC 21 §13's "§8.1 privilege" steps over Kerberos, a principal
// mapped to uid 0 restoring other owners with tar xpf under no_root_squash
// and squashed under root_squash, are not here: no sign-in binds a Kerberos
// name to root yet (identity's resolve), so root through a sec=krb5 mount
// acts as anonymous. Add them once a sign-in maps a name to root.
func TestKerberosNFSv41Flavors(t *testing.T) {
	s := helpers.Start(t)
	kdc, _ := newRealm(t, s.Addr)
	setKeytab(t, kdc)
	sh := helpers.NewShare(t, "krb41")
	helpers.Grant(t, sh, entity.Everyone.ID.String(), helpers.Read)
	sys := mount(t, sh, "4.1")
	openRoot(t, sh, sys)
	alice := kerberosUser(t, kdc, sh, "alice")

	for _, sec := range []string{"krb5", "krb5i"} {
		m := mountSec(t, sh, sec)
		f := filepath.Join(m.Path, "alice-"+sec)
		if err := framework.WriteFileAsUID(t, alice.UID, helpers.NoGroup, f, []byte(sec)); err != nil {
			t.Fatalf("alice creating %s over sec=%s: %v", f, sec, err)
		}
		if got := ownerUID(t, sys, f); got != alice.UID {
			t.Errorf("the owner of the file alice created over sec=%s: uid %d, want alice's %d", sec, got, alice.UID)
		}
	}

	m := mountSec(t, sh, "krb5p")
	f := filepath.Join(m.Path, "alice-krb5p")
	want := []byte("written over krb5p " + rand.Text() + rand.Text())
	stop := framework.Capture(t, s.NFSPort)
	if err := framework.WriteFileAsUID(t, alice.UID, helpers.NoGroup, f, want); err != nil {
		t.Fatalf("alice creating %s over sec=krb5p: %v", f, err)
	}
	dropCaches(t)
	if got, err := framework.ReadFileAsUID(t, alice.UID, helpers.NoGroup, f); err != nil || !bytes.Equal(got, want) {
		t.Errorf("alice reading %s back over sec=krb5p: %q, %v; want %q", f, got, err, want)
	}
	pcap := stop()
	if got := ownerUID(t, sys, f); got != alice.UID {
		t.Errorf("the owner of the file alice created over sec=krb5p: uid %d, want alice's %d", got, alice.UID)
	}
	private := map[string]bool{}
	for _, c := range framework.TsharkFields(t, pcap, s.NFSPort, fmt.Sprintf("rpc.msgtyp == %d && rpc.authgss.service == %d", rpcCall, gssPrivacy), "rpc.xid") {
		private[c[0]] = true
	}
	if len(private) == 0 {
		t.Errorf("no call in the capture of alice's write and read over sec=krb5p is under RPCSEC_GSS's privacy service")
	}
	for _, r := range framework.TsharkFields(t, pcap, s.NFSPort, "nfs.opcode", "rpc.xid", "rpc.msgtyp", "nfs.opcode") {
		if private[r[0]] {
			t.Errorf("NFS operations %s decode from xid %s (message type %s), a call under privacy or its reply", r[2], r[0], r[1])
		}
	}
	raw, err := os.ReadFile(pcap)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, want) {
		t.Errorf("the capture of the sec=krb5p mount holds the bytes alice wrote, %q, in clear", want)
	}
}

// The kernel's NFSv4.1 client against a share whose export policy asks a
// ticket of every caller: a sec=krb5 mount while the server holds no keytab,
// its ticket refused, fails as the server refused it and leaves nothing
// mounted. Once the server holds the keytab, a sec=sys mount fails and
// leaves nothing mounted, and the flavours the server answered for the share
// in its capture hold Kerberos and no AUTH_SYS; a mount naming no flavour
// negotiates a Kerberos one. Catches a refused or unoffered Kerberos mount
// falling back to an anonymous one, and AUTH_SYS offered or admitted below
// the share's proof floor.
//
// decision: the flavours read are the SECINFO answer the client asks for
// the share once the server refuses it AUTH_SYS there, not a SECINFO_NO_NAME
// answer: the client sends SECINFO_NO_NAME for the pseudo root alone, which
// lists every flavour a share below it offers, AUTH_SYS among them while
// another share offers it, and a mount naming no flavour asks SECINFO for
// the share only when that list puts AUTH_SYS before Kerberos, which the
// order of the server's shares decides.
func TestKerberosNFSv41Negotiation(t *testing.T) {
	s := helpers.Start(t)
	kdc, _ := newRealm(t, s.Addr)
	sh := helpers.NewKerberosShare(t, "krbonly")
	helpers.Grant(t, sh, entity.Everyone.ID.String(), helpers.Read)

	src := s.Addr + ":/" + sh.Name
	before := mounts(t, src)
	if _, err := helpers.MountNFS(t, sh, "4.1", "krb5"); err == nil {
		t.Fatalf("mounting %s over NFSv4.1 sec=krb5 before the server holds a keytab succeeded, want a refusal", sh.Name)
	} else if !strings.Contains(err.Error(), "access denied") {
		framework.SkipOrFailKerberosMount(t, "the sec=krb5 mount with no keytab on the server failed with %v, want the server's refusal (access denied)", err)
	}
	if after := mounts(t, src); after != before {
		t.Fatalf("mounts of %s after the refused sec=krb5 mount: %d, want the %d before it", src, after, before)
	}

	setKeytab(t, kdc)
	stop := framework.Capture(t, s.NFSPort)
	_, err := helpers.MountNFS(t, sh, "4.1", "sys")
	pcap := stop()
	if err == nil {
		t.Errorf("mounting %s, which asks a ticket of every caller, over NFSv4.1 sec=sys succeeded, want a refusal", sh.Name)
	}
	if after := mounts(t, src); after != before {
		t.Errorf("mounts of %s after the sec=sys mount: %d, want the %d before it", src, after, before)
	}
	answers := framework.TsharkFields(t, pcap, s.NFSPort, fmt.Sprintf("rpc.msgtyp == %d && nfs.opcode == %d", rpcReply, opSecinfo), "nfs.secinfo.flavor")
	if len(answers) == 0 {
		t.Errorf("no SECINFO answer in the capture of the sec=sys mount of %s, want the flavours the share offers", sh.Name)
	}
	for _, a := range answers {
		if offered := strings.Split(a[0], ","); slices.Contains(offered, strconv.Itoa(authSys)) || !slices.Contains(offered, strconv.Itoa(authGSS)) {
			t.Errorf("the server's SECINFO answer for %s lists flavours %v, want RPCSEC_GSS's and no AUTH_SYS", sh.Name, offered)
		}
	}

	m, err := helpers.MountNFSWith(t, sh, fmt.Sprintf("vers=4.1,port=%d,actimeo=0,retry=0", s.NFSPort))
	if err != nil {
		t.Fatalf("mounting %s over NFSv4.1 naming no flavour: %v", sh.Name, err)
	}
	opts := mountOptions(t, m.Path)
	if i := slices.IndexFunc(opts, func(o string) bool { return strings.HasPrefix(o, "sec=") }); i < 0 || !strings.HasPrefix(opts[i], "sec=krb5") {
		t.Errorf("the mount of %s naming no flavour has options %v, want a Kerberos flavour negotiated", sh.Name, opts)
	}
}

// The kernel's NFSv4.1 client over sec=krb5 across a rotation of the
// server's keytab to one holding new keys alone: alice's mount from before
// the rotation still reads her file, through the context it set up with a
// ticket the new keytab cannot decrypt, and a new mount serves bob, whose
// ticket for the server comes after the rotation, at his first call.
// Catches a keytab read once, and a rotation that drops the contexts it
// finds.
//
// decision: rpc.gssd's machine ticket for root's calls comes from the
// realm's nfs/ keys, as client and server run on one host and so share
// those names: the host takes the new keytab too, and the machine ticket,
// encrypted in the old key, is dropped, as an operator rotating a client's
// own keys would. Alice keeps hers.
func TestKerberosNFSv41KeytabRotation(t *testing.T) {
	s := helpers.Start(t)
	kdc, hosts := newRealm(t, s.Addr)
	keytab := setKeytab(t, kdc)
	sh := helpers.NewShare(t, "rotate")
	helpers.Grant(t, sh, entity.Everyone.ID.String(), helpers.Read)
	sys := mount(t, sh, "4.1")
	openRoot(t, sh, sys)
	// Both accounts come before any mount, so their removal follows the
	// unmounts that return the delegations the server granted them: a
	// delegation its holder's deleted account cannot return keeps the
	// client's ID on the server past the test.
	alice := kerberosUser(t, kdc, sh, "alice")
	bob := kerberosUser(t, kdc, sh, "bob")
	first := mountSec(t, sh, "krb5")
	mine := filepath.Join(first.Path, "alice-before")
	want := []byte("before the rotation")
	if err := framework.WriteFileAsUID(t, alice.UID, helpers.NoGroup, mine, want); err != nil {
		t.Fatalf("alice creating %s over sec=krb5: %v", mine, err)
	}

	kdc.RotateKeys(t, "nfs", hosts)
	if err := kdc.InstallSystemKerberos(t); err != nil {
		t.Fatalf("installing the rotated keytab for rpc.gssd: %v", err)
	}
	kdc.RemoveMachineCCache()
	keytab.Replace(t, readKeytab(t, kdc))

	second := mountSec(t, sh, "krb5")
	theirs := filepath.Join(second.Path, "bob-after")
	if err := framework.WriteFileAsUID(t, bob.UID, helpers.NoGroup, theirs, []byte("after the rotation")); err != nil {
		t.Errorf("bob creating %s through a mount made after the rotation: %v", theirs, err)
	} else if got := ownerUID(t, sys, theirs); got != bob.UID {
		t.Errorf("the owner of the file bob created after the rotation: uid %d, want bob's %d", got, bob.UID)
	}
	dropCaches(t)
	if got, err := framework.ReadFileAsUID(t, alice.UID, helpers.NoGroup, mine); err != nil || !bytes.Equal(got, want) {
		t.Errorf("alice reading %s through the mount made before the rotation: %q, %v; want %q", mine, got, err, want)
	}
}

// newRealm starts a test realm's KDC with an nfs/ principal for every name
// the kernel's client may name the server at addr by, and installs the realm
// for rpc.gssd, whose machine ticket for root's calls comes from the realm's
// keytab as the host's; it returns the KDC and those names. The server holds
// no keytab yet.
func newRealm(t *testing.T, addr string) (*framework.KDCHelper, []string) {
	t.Helper()
	kdc := framework.NewKDCHelper(t, framework.KDCConfig{})
	hosts := nfsHosts(t, addr)
	for _, h := range hosts {
		kdc.AddServicePrincipal(t, "nfs", h)
	}
	if err := kdc.InstallSystemKerberos(t); err != nil {
		framework.SkipOrFailKerberosMount(t, "installing the test realm for rpc.gssd: %v", err)
	}
	t.Cleanup(kdc.RemoveMachineCCache)
	return kdc, hosts
}

// setKeytab gives the server the realm's keytab as KeytabPath holds it.
func setKeytab(t *testing.T, kdc *framework.KDCHelper) *helpers.Keytab {
	t.Helper()
	return helpers.SetKeytab(t, readKeytab(t, kdc))
}

// readKeytab is the realm's keytab as KeytabPath holds it.
func readKeytab(t *testing.T, kdc *framework.KDCHelper) []byte {
	t.Helper()
	b, err := os.ReadFile(kdc.KeytabPath())
	if err != nil {
		t.Fatalf("reading the realm's keytab: %v", err)
	}
	return b
}

// kerberosUser creates an account named after prefix, granted read-write
// on sh, with a principal of its name in the realm and a ticket where
// rpc.gssd finds the tickets of the account's uid.
func kerberosUser(t *testing.T, kdc *framework.KDCHelper, sh helpers.Share, prefix string) helpers.Account {
	t.Helper()
	a := helpers.NewAccount(t, prefix, "", 0)
	helpers.Grant(t, sh, a.ID, helpers.ReadWrite)
	kdc.AddPrincipal(t, a.Name, a.Password)
	kdc.KinitForNFSUser(t, a.Name, a.Password, a.UID)
	return a
}

// mountSec mounts sh over NFSv4.1 under the Kerberos flavour sec, failing t
// when it cannot.
func mountSec(t *testing.T, sh helpers.Share, sec string) *framework.Mount {
	t.Helper()
	m, err := helpers.MountNFS(t, sh, "4.1", sec)
	if err != nil {
		t.Fatalf("mounting %s over NFSv4.1 sec=%s: %v", sh.Name, sec, err)
	}
	return m
}

// ownerUID is the uid stat reads as the owner of the file name, as the
// mount m holds it: an AUTH_SYS mount, over which the server spells an owner
// as its number, which the kernel's client takes as it is.
func ownerUID(t *testing.T, m *framework.Mount, name string) uint32 {
	t.Helper()
	return statField(t, 0, "%u", filepath.Join(m.Path, filepath.Base(name)))
}

// dropCaches drops the kernel's page cache, so a read that follows goes to
// the server.
func dropCaches(t *testing.T) {
	t.Helper()
	if err := os.WriteFile("/proc/sys/vm/drop_caches", []byte("3"), 0); err != nil {
		t.Fatalf("dropping the page cache: %v", err)
	}
}
