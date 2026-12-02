package nfs

import (
	"bytes"
	"testing"
)

// Over loopback, through core, knfsd's captured NFSv4.0 COMPOUND of PUTROOTFH
// and GETATTR of lease_time, sent over AUTH_SYS, is answered byte for byte as
// knfsd answered it. The GETATTR is bounded by its request: at its reply's
// MaxWire, which holds every attribute at its tag's maximum, the COMPOUND
// would pass the record cap and be refused NFS4ERR_RESOURCE before PUTROOTFH
// ran (RFC 21 section 2.3, RFC 20 sections 4.7 and 5.4).
func TestGetattrOverLoopbackAnswersAsKnfsd(t *testing.T) {
	c := dial(t, serve(t, leakChecked(t), nfsSettings(only4)))
	want := golden(t, "knfsd-nfs4-nfs40-putrootfh-getattr-reply")
	if got := ask(t, c, golden(t, "knfsd-nfs4-nfs40-putrootfh-getattr-call")); !bytes.Equal(got, want) {
		t.Errorf("PUTROOTFH, GETATTR answered\n%x\nknfsd\n%x", got, want)
	}
}
