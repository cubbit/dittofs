package node_test

import (
	"encoding/binary"
	"net/netip"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
)

// A node that holds no key for a cifs name refuses a client that offers Kerberos
// alone, and its log says so in one line: the client, the mechanism, and that the
// server could not judge it. Catches a node that has lost its key and turns such
// clients away with nothing in its log.
func TestANodeWithNoKeyLogsTheKerberosItRefuses(t *testing.T) {
	build, logged := loggedNode(node.New)
	h := nodetest.New(t, nodetest.InMemory(), nodetest.WithNew(build))
	port := freePort(t)
	putSettings(t, h, adapterRows("adapters.smb", true, port))
	started(t, h)
	ctx := gssWithin(t)
	c, err := smbclient.Dial(ctx, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	const dialects = 36 // where a NEGOTIATE's body lists them (MS-SMB2 2.2.3), its StructureSize too
	body := make([]byte, dialects+2)
	binary.LittleEndian.PutUint16(body, dialects)
	binary.LittleEndian.PutUint16(body[2:], 1) // DialectCount
	binary.LittleEndian.PutUint16(body[dialects:], wire.Dialect210)
	if r, err := c.Negotiate(ctx, smbclient.Encode(smbclient.Request{Command: wire.CommandNegotiate, Credits: 1, Body: body})); err != nil || r.Status != 0 {
		t.Fatalf("a NEGOTIATE was answered %+v, %v, want a success", r, err)
	}
	if r, err := c.NewSession().SignIn(ctx, gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDKerberos})); err != nil || r.Status != wire.StatusLogonFailure {
		t.Fatalf("Kerberos alone was answered %+v, %v, want STATUS_LOGON_FAILURE", r, err)
	}
	var lines []string
	for l := range strings.Lines(logged()) {
		if strings.Contains(l, `msg="identity: logon"`) {
			lines = append(lines, l)
		}
	}
	const want = "outcome=unavailable mechanism=kerberos protocol=smb client=127.0.0.1\n"
	if len(lines) != 1 || !strings.HasSuffix(lines[0], want) {
		t.Errorf("the logon lines are %q, want one that ends %q", lines, want)
	}
}
