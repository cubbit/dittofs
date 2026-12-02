package nfs

import (
	"slices"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	v3 "github.com/cubbit/dittofs/internal/adapter/nfs/ops/v3"
)

// gated is every NFSv3 procedure past NULL that ops/v3 serves, with the
// capture whose call's arguments the gate sends, MNT's handle in place of
// the capture's.
var gated = map[uint32]string{
	1:  "knfsd-nfs3-nfs3-getattr-call",     // GETATTR
	2:  "rfc-nfs3-setattr-call",            // SETATTR
	3:  "knfsd-nfs3-nfs3-lookup-call",      // LOOKUP
	4:  "knfsd-nfs3-nfs3-access-call",      // ACCESS
	5:  "rfc-nfs3-readlink-call",           // READLINK
	6:  "knfsd-nfs3-nfs3-read-call",        // READ
	7:  "knfsd-nfs3-nfs3-write-call",       // WRITE
	8:  "knfsd-nfs3-nfs3-create-call",      // CREATE
	9:  "rfc-nfs3-mkdir-call",              // MKDIR
	10: "rfc-nfs3-symlink-call",            // SYMLINK
	11: "rfc-nfs3-mknod-call",              // MKNOD
	12: "knfsd-nfs3-nfs3-remove-call",      // REMOVE
	13: "rfc-nfs3-rmdir-call",              // RMDIR
	14: "rfc-nfs3-rename-call",             // RENAME
	15: "rfc-nfs3-link-call",               // LINK
	16: "rfc-nfs3-readdir-call",            // READDIR
	17: "knfsd-nfs3-nfs3-readdirplus-call", // READDIRPLUS
	18: "rfc-nfs3-fsstat-call",             // FSSTAT
	19: "knfsd-nfs3-nfs3-fsinfo-call",      // FSINFO
	20: "knfsd-nfs3-nfs3-pathconf-call",    // PATHCONF
	21: "rfc-nfs3-commit-call",             // COMMIT
}

// On a share whose MinProof is Ticket, MNT over AUTH_SYS is answered the
// share's Kerberos flavours and its root handle, since the route states
// HostCall on it and admission skips the minimums for it; every NFSv3
// procedure ops/v3 serves past NULL, sent over AUTH_SYS with that handle, is
// rejected AUTH_TOOWEAK, its status at the RPC layer, so the handle is gated
// like any other (RFC 21 sections 6.3 and 13, RFC 17 section 4.9).
func TestMNTsHandleIsGatedOnAKerberosOnlyShare(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	mem, addr := s3Server(t, spans)
	exportAs(t, mem, "ticket", "integrity")
	c := client(t, addr)
	cred := nfsclient.AuthSys(100, 100)

	rep, err := c.Do(within(t), nfsclient.Call{Prog: progMount, Vers: 3, Proc: 1, Cred: cred, Args: goldenArgs(t, "knfsd-nfs3-nfs3-mount-mnt-call")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Denied || rep.Stat != 0 {
		t.Fatalf("MNT answered %+v, want an accepted success", rep)
	}
	var mnt mnt3Reply
	decodeAll(t, &mnt, rep.Body)
	if mnt.Status != 0 || len(mnt.OK.Handle) == 0 || !slices.Equal(mnt.OK.Flavors, []uint32{authKrb5p, authKrb5i}) {
		t.Fatalf("MNT answered status %d, handle %x, flavours %v; want 0, the root's handle, [%d %d]",
			mnt.Status, mnt.OK.Handle, mnt.OK.Flavors, authKrb5p, authKrb5i)
	}

	for code, op := range v3.Table(&v3.Handlers{}).Ops {
		if _, ok := gated[code]; code != 0 && !ok {
			t.Errorf("ops/v3 serves %s, procedure %d, with no row in the gate table", op.Name, code)
		}
	}
	for code, call := range gated {
		args := withHandle(goldenArgs(t, call), mnt.OK.Handle)
		if code == 15 {
			// LINK's directory, the handle after its file's, is the one
			// the service admits first, so it carries MNT's handle too.
			fh := opaque(mnt.OK.Handle)
			args = append(fh, withHandle(args[len(fh):], mnt.OK.Handle)...)
		}
		got, err := c.Do(within(t), nfsclient.Call{Prog: progNFS, Vers: 3, Proc: code, Cred: cred, Args: args})
		if err != nil {
			t.Errorf("procedure %d: %v", code, err)
			continue
		}
		if !got.Denied || got.Stat != authTooWeak {
			t.Errorf("procedure %d with MNT's handle answered %+v, want denied AUTH_TOOWEAK", code, got)
		}
	}

	for _, s := range spans.Ended() {
		if !strings.HasPrefix(s.Name(), "adapter.nfs3.") {
			t.Errorf("a call was traced as %s, outside nfs3", s.Name())
		}
	}
}
