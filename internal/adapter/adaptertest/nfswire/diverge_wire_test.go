//go:build wirediff

package nfswire

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// TestCheckDivergences checks one diff of one script against the NFS
// divergence list, as nfs-wire.sh diff ends: NFSWIRE_SCRIPT the script,
// NFSWIRE_DIFF the diff pcap-diff.sh wrote. A line no entry of the script
// excuses fails, naming the line; an entry of the script no line holds
// fails, naming the entry, which no longer differs and must be removed.
func TestCheckDivergences(t *testing.T) {
	name := os.Getenv("NFSWIRE_SCRIPT")
	if name == "" {
		t.Fatal("NFSWIRE_SCRIPT is unset: the script whose diff to check must be named")
	}
	path := os.Getenv("NFSWIRE_DIFF")
	if path == "" {
		t.Fatal("NFSWIRE_DIFF is unset: the diff to check must be named")
	}
	diff, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := loadDivergences(divergencesFile)
	if err != nil {
		t.Fatal(err)
	}
	unexcused, stale := check(name, diff, entries)
	for _, l := range unexcused {
		t.Errorf("%s: no divergence excuses %q", name, l)
	}
	for _, e := range stale {
		t.Errorf("%s: the divergence %s no longer differs: remove it", name, e)
	}
}

// The node's share list as the recipe's knfsd exports it: the share every
// script runs on, and the referral's, each in a namespace of its own on a
// remote store no call reaches.
var (
	nodeStore  = [16]byte{0: 'w', 15: 1}
	nodeShares = []string{exportName, referralShare}
)

// The waits TestRunOnNode bounds: the node's reconcile catching up with
// the records it wrote, and nfs-wire.sh starting its capture; the pause
// between two polls of either; and the port file's mode, readable by the
// root that captures.
const (
	reconcileStall = 2 * time.Minute
	captureStall   = 2 * time.Minute
	pollPause      = 10 * time.Millisecond
	portFileMode   = 0o644
)

// TestRunOnNode runs the script NFSWIRE_SCRIPT against DittoFS: the
// composed node, serving NFS on loopback at a port the system picks, over
// the two shares the recipe exports, the script's uid a user granted both,
// and the referral's share holding an ordinary directory of its name, NFS
// over TLS offered on a certificate of its own, and the journal's spares
// made before the first call. With
// NFSWIRE_PORT_FILE set, as nfs-wire.sh record --target node sets it, it
// writes the port there and waits for NFSWIRE_CAPTURING_FILE to exist,
// written once the capture on that port has started; without, it runs at
// once. A lease wait advances the node's clock. With -v it logs each
// step's leading status.
func TestRunOnNode(t *testing.T) {
	name := os.Getenv("NFSWIRE_SCRIPT")
	if name == "" {
		t.Fatal("NFSWIRE_SCRIPT is unset: the script to run must be named")
	}
	h := nodetest.New(t, nodetest.InMemory())
	nodeSetUp(t, h)
	addr := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), nodeReady(t, h))
	nodeTree(t, addr)

	if portFile := os.Getenv("NFSWIRE_PORT_FILE"); portFile != "" {
		capturing := os.Getenv("NFSWIRE_CAPTURING_FILE")
		if capturing == "" {
			t.Fatal("NFSWIRE_CAPTURING_FILE is unset: the file the capture's start is told by must be named")
		}
		tmp := portFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(int(addr.Port()))+"\n"), portFileMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, portFile); err != nil {
			t.Fatal(err)
		}
		// The capture's start is told by a file nfs-wire.sh writes:
		// polling it is waiting on the condition itself.
		for bound := time.Now().Add(captureStall); ; {
			if _, err := os.Stat(capturing); err == nil {
				break
			} else if !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			if time.Now().After(bound) {
				t.Fatalf("no capture started on port %d within %v: %s never appeared", addr.Port(), captureStall, capturing)
			}
			time.Sleep(pollPause)
		}
	}

	wait := leaseOut(h.Clock().Advance, func() int64 { return connectionReserved(t, h) })
	steps, err := runWaiting(t.Context(), addr, addr, name, wait)
	// Each step's leading status, for the reader of a hand run's -v log.
	for _, st := range steps {
		status, _ := NewReader(st.body).Uint32()
		t.Logf("%s: status %d", st.name, status)
	}
	if err != nil {
		t.Fatalf("the script failed on the node: %v", err)
	}
}

// nodeSetUp writes the records the run needs and starts the node: NFS enabled at port 0 and offering TLS, the remote store
// the shares' namespaces name, the shares, everyone granted read and write
// on each, no squash, so the tree is laid out as root as knfsd's is, and
// the script's uid and gid.
func nodeSetUp(t *testing.T, h *nodetest.Harness) {
	t.Helper()
	cp := h.Store().ControlPlane()
	shares := make([]entity.Share, len(nodeShares))
	// NFS over TLS offered, as tls-probe's AUTH_TLS probe needs and the
	// recipe's tlshd offers it: opportunistic, so no other script's calls,
	// none of which probe, are answered otherwise.
	offer := settings.TLS{Mode: "opportunistic"}
	offer.CertFile, offer.KeyFile = writeSelfSigned(t)
	b, err := json.Marshal(offer)
	if err != nil {
		t.Fatal(err)
	}
	tlsOn := string(b)
	err = cp.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		inst := entity.SettingScope{Kind: entity.ScopeInstallation}
		for k, v := range map[string]string{"adapters.nfs.enabled": "true", "adapters.nfs.port": "0", "adapters.nfs.tls": tlsOn} {
			if _, err := tx.PutSetting(entity.Setting{Scope: inst, Key: k, Value: []byte(v)}, 0); err != nil {
				return err
			}
		}
		remote := entity.SettingScope{Kind: entity.ScopeRemote, ID: nodeStore}
		if _, err := tx.PutSetting(entity.Setting{Scope: remote, Key: "endpoint", Value: []byte(`"https://store.invalid"`)}, 0); err != nil {
			return err
		}
		for i, name := range nodeShares {
			ns := entity.Namespace{ID: entity.NewNamespaceID(), Store: nodeStore}
			if _, err := tx.PutNamespace(ns, 0); err != nil {
				return err
			}
			shares[i] = entity.Share{ID: entity.NewShareID(), Name: name, Path: "/" + name, Root: entity.NewFileID(),
				Namespaces: []entity.NamespaceGen{{Generation: 1, Namespace: ns.ID}}}
			if _, err := tx.PutShare(shares[i], 0); err != nil {
				return err
			}
			if _, err := tx.SetGrant(entity.ShareGrant{Share: shares[i].ID, Principal: entity.Everyone, Access: entity.AccessReadWrite}, 0); err != nil {
				return err
			}
		}
		uid, gid := strconv.Itoa(scriptUID), strconv.Itoa(scriptGID)
		u := entity.User{Principal: entity.NewUser(), Name: "nfswire", IDs: entity.ProtocolIDs{
			{Scheme: entity.SchemeUID, Value: uid}, {Scheme: entity.SchemeSID, Value: "sid-" + uid},
		}}
		if _, err := tx.PutUser(u, 0, entity.Alloc{}); err != nil {
			return err
		}
		g := entity.Group{Principal: entity.NewGroup(), Name: "nfswire", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: gid}}}
		_, err := tx.PutGroup(g, 0, entity.Alloc{RID: true})

		return err
	})
	if err != nil {
		t.Fatalf("write the run's records: %v", err)
	}
	for _, sh := range shares {
		pol, err := cp.ExportPolicy(t.Context(), sh.ID)
		if err != nil {
			t.Fatalf("read %s's export policy: %v", sh.Name, err)
		}
		pol.Squash = entity.SquashNone
		if _, err := cp.PutExportPolicy(t.Context(), pol, pol.Version); err != nil {
			t.Fatalf("write %s's export policy: %v", sh.Name, err)
		}
	}

	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := h.Node().Stop(t.Context()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
}

// nodeReady advances the node's clock a second at a time until its status
// record, which it writes each second of its clock, shows it reconciled
// through the counters as they are now and its NFS adapter serving, and its
// journal's pool holds every spare it keeps, and answers the TCP port that
// adapter bound. A pool still making its first spares after the node starts
// refuses a write retry-later, which NFSv3 answers NFS3ERR_JUKEBOX, so a
// script run before then would diff against knfsd on a WRITE no client would
// see refused once the node had settled. Polling the record and the series,
// with a short pause for the passes the advance released, waits on the
// conditions themselves.
func nodeReady(t *testing.T, h *nodetest.Harness) uint16 {
	t.Helper()
	c, err := h.Store().Nodes().Counters(t.Context())
	if err != nil {
		t.Fatalf("read the counters: %v", err)
	}
	for bound := time.Now().Add(reconcileStall); ; {
		port := servingPort(t, h, c)
		spares := journalSpares(t, h)
		if port != 0 && spares >= nodetest.JournalSpares {
			return port
		}
		if time.Now().After(bound) {
			t.Fatalf("the node did not report the counters %+v reconciled, NFS serving (port %d) and %d of %d journal spares ready in %v",
				c, port, spares, nodetest.JournalSpares, reconcileStall)
		}
		h.Clock().Advance(time.Second)
		time.Sleep(pollPause)
	}
}

// servingPort is the TCP port the node's status record shows its NFS
// adapter serving on, once the record shows it reconciled through the
// counters c, and zero before.
func servingPort(t *testing.T, h *nodetest.Harness, c metadata.Counters) uint16 {
	t.Helper()
	for st, err := range h.Store().Nodes().NodeStatuses(t.Context(), entity.NodeID{}) {
		if err != nil {
			t.Fatalf("read the node's status: %v", err)
		}
		if st.Node != h.NodeID() || st.Settings < c.Settings || st.ShareList < c.ShareList || st.Principals < c.Principals {
			continue
		}
		for _, a := range st.Adapters {
			if a.Protocol == "nfs" && a.State == entity.AdapterServing && a.Port != 0 {
				return a.Port
			}
		}
	}

	return 0
}

// connectionReserved is the bytes the node's connection-state pool holds,
// as its memory_pool_reserved_bytes series reports them.
func connectionReserved(t *testing.T, h *nodetest.Harness) int64 {
	t.Helper()
	v, ok := gauge(t, h, "dittofs_memory_pool_reserved_bytes", "pool", "connection")
	if !ok {
		t.Fatal("the node reports no connection pool's reserved bytes")
	}

	return int64(v)
}

// journalSpares is the content spares the pool of the node's one journal
// holds, as its journal_spares series reports them: zero while the node
// reports no journal series.
func journalSpares(t *testing.T, h *nodetest.Harness) int {
	t.Helper()
	v, _ := gauge(t, h, "dittofs_journal_spares", "", "")
	return int(v)
}

// gauge is the value of the node's gauge series name, the one carrying the
// label key at value when key is set, and false when none is reported.
func gauge(t *testing.T, h *nodetest.Harness, name, key, value string) (float64, bool) {
	t.Helper()
	families, err := h.Metrics().Registry().Gather()
	if err != nil {
		t.Fatalf("gather the node's series: %v", err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if key == "" {
				return m.GetGauge().GetValue(), true
			}
			for _, l := range m.GetLabel() {
				if l.GetName() == key && l.GetValue() == value {
					return m.GetGauge().GetValue(), true
				}
			}
		}
	}

	return 0, false
}

// op4SetAttr is SETATTR's operation code (RFC 7530 section 16.32), and
// modeOpen the mode of the recipe's tmpfs at the export, mode=0777.
const (
	op4SetAttr = 34
	modeOpen   = 0o777
)

// nodeTree lays out the shares as the recipe's knfsd holds them, through
// the node's NFS as root, on shares that squash nobody, before any capture
// starts: the script's share's root writable by everyone, as the recipe's
// tmpfs of mode 0777, and the referral's directory in its share.
func nodeTree(t *testing.T, addr netip.AddrPort) {
	t.Helper()
	c, err := nfsclient.Dial(t.Context(), addr)
	if err != nil {
		t.Fatalf("dial the node's NFS: %v", err)
	}
	defer func() { _ = c.Close() }()
	s := &session{nfs: c, mount: c, cred: nfsclient.AuthSys(0, 0)}

	// SETATTR4args (RFC 7530 section 16.32.1): the anonymous stateid and
	// an fattr4 of the mode alone.
	var o ops
	o.op(op4PutRootFH)
	o.op(op4Lookup).String(exportName)
	w := o.op(op4SetAttr)
	stateid{other: make([]byte, otherLen)}.put(w)
	fattr4Mode(w, modeOpen)
	// CREATE4args (section 16.4.1): NF4DIR, the name, a mode.
	var d ops
	d.op(op4PutRootFH)
	d.op(op4Lookup).String(referralShare)
	w = d.op(op4Create)
	w.Uint32(nf4Dir)
	w.String(referralDir)
	fattr4Mode(w, modeDir)
	for step, o := range map[string]*ops{"chmod-root": &o, "mkdir-ref": &d} {
		if _, status, err := compound(t.Context(), s, step, minor0, o); err != nil || status != nfs4OK {
			t.Fatalf("%s on the node: status %d, %v; want NFS4_OK", step, status, err)
		}
	}
}
