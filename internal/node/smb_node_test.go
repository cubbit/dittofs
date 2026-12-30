package node_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"net/netip"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// SMB's rows on the composed node: a real store, journal and identity under the
// adapter, and smbclient's scripted client in front of it. Each command, status and
// offset below is written from MS-SMB2 and MS-ERREF, sharing no table with the server
// it checks.
const (
	smbTreeConnect    = 0x0003
	smbTreeDisconnect = 0x0004
	smbCreate         = 0x0005
	smbClose          = 0x0006
	smbFlush          = 0x0007
	smbWrite          = 0x0009
	smbLock           = 0x000A
	smbIoctl          = 0x000B
	smbEcho           = 0x000D
	smbOplockBreak    = 0x0012

	smbOK                    = 0
	smbPending               = 0x00000103
	smbNotifyCleanup         = 0x0000010B
	smbInvalidParameter      = 0xC000000D
	smbAccessDenied          = 0xC0000022
	smbNameNotFound          = 0xC0000034
	smbSharingViolation      = 0xC0000043
	smbFileLockConflict      = 0xC0000054
	smbLockNotGranted        = 0xC0000055
	smbDiskFull              = 0xC000007F
	smbNetworkNameDeleted    = 0xC00000C9
	smbInsufficientResources = 0xC000009A
	smbIODeviceError         = 0xC0000185
	smbFileNotAvailable      = 0xC0000467
)

// smbStatus names a status these rows read, for a failure message.
func smbStatus(st uint32) string {
	switch st {
	case smbOK:
		return "STATUS_SUCCESS"
	case smbPending:
		return "STATUS_PENDING"
	case smbInvalidParameter:
		return "STATUS_INVALID_PARAMETER"
	case smbAccessDenied:
		return "STATUS_ACCESS_DENIED"
	case smbNameNotFound:
		return "STATUS_OBJECT_NAME_NOT_FOUND"
	case smbSharingViolation:
		return "STATUS_SHARING_VIOLATION"
	case smbLockNotGranted:
		return "STATUS_LOCK_NOT_GRANTED"
	case smbFileLockConflict:
		return "STATUS_FILE_LOCK_CONFLICT"
	case smbDiskFull:
		return "STATUS_DISK_FULL"
	case smbNotifyCleanup:
		return "STATUS_NOTIFY_CLEANUP"
	case smbNetworkNameDeleted:
		return "STATUS_NETWORK_NAME_DELETED"
	case smbInsufficientResources:
		return "STATUS_INSUFFICIENT_RESOURCES"
	case smbIODeviceError:
		return "STATUS_IO_DEVICE_ERROR"
	case smbFileNotAvailable:
		return "STATUS_FILE_NOT_AVAILABLE"
	}
	return fmt.Sprintf("status %#08x", st)
}

// smbCommand names a command these rows put off, for a failure message.
func smbCommand(cmd uint16) string {
	switch cmd {
	case smbCreate:
		return "CREATE"
	case smbFlush:
		return "FLUSH"
	case smbWrite:
		return "WRITE"
	case smbIoctl:
		return "IOCTL"
	}
	return fmt.Sprintf("command %#x", cmd)
}

// smbUser and smbPassword are the local user every SMB client here signs in as.
const smbUser, smbPassword = "bob", "bob's password"

// smbNode is a durNode that serves SMB, and no NFS, to smbUser.
type smbNode struct{ *durNode }

// buildSMBNode is an smbNode under rows, settings beside the ones that turn SMB on. Its
// caller checks for leaks, as buildDurNode's does.
func buildSMBNode(t *testing.T, rows map[string]string, extra []journal.Option, opts ...nodetest.Option) *smbNode {
	t.Helper()
	return &smbNode{buildDurNode(t, func(h *nodetest.Harness) {
		all := adapterRows("adapters.smb", true, 0)
		maps.Copy(all, rows)
		putSettings(t, h, all)
		ntlmUser(t, h, sealer(t, h), smbUser, smbPassword)
	}, extra, opts...)}
}

// beside is a share of its own on n's node, called name.
func (n *smbNode) beside(t *testing.T, name string) *smbNode {
	t.Helper()
	sh := openShare(t, n.h, name)
	caughtUp(t, n.h)
	return &smbNode{&durNode{h: n.h, sh: sh, root: entity.NewHandle(sh.ID, sh.Root)}}
}

// series is the value of the node's series name for SMB.
func (n *smbNode) series(t *testing.T, name string) float64 {
	t.Helper()
	return seriesValue(t, n.h.Metrics().Registry(), "dittofs_"+name, []string{"smb"})
}

// smbConn is a client's connection, which one session or many share. Its opens are made
// one request at a time; from the first of sends on, a goroutine reads every reply, so
// any number of requests may be on their way at once.
type smbConn struct {
	*smbclient.Client

	mu      sync.Mutex
	credits int                 // what the client holds
	sent    map[uint64]*smbSent // by message ID, up to each one's final reply; nil before the first
	broken  error               // what ended the reading
}

// smbOpen is an open of one file, by a session and on a tree of its own.
type smbOpen struct {
	*smbclient.Session
	conn *smbConn
	tree uint32
	id   []byte // its FileId
}

// open is an open of the file at path in sh on a connection of its own.
func (n *smbNode) open(t *testing.T, sh entity.Share, path string) *smbOpen {
	t.Helper()
	return n.connect(t, 16).open(t, sh, path)
}

// connect is a new connection that has negotiated and whose client holds credits. Those it
// makes are all of one machine.
func (n *smbNode) connect(t *testing.T, credits uint16) *smbConn {
	t.Helper()
	return n.machine(t, 1, credits)
}

// machine is connect for the machine that calls itself id.
func (n *smbNode) machine(t *testing.T, id byte, credits uint16) *smbConn {
	t.Helper()
	c, err := smbclient.Dial(durWithin(t), netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), n.h.Node().SMBPort()))
	if err != nil {
		t.Fatalf("connect to SMB: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	const largeMTU, persistentHandles = 0x4, 0x10
	offer := smbclient.Offer{GUID: [16]byte{id}, Dialects: []uint16{0x0311}, Capabilities: largeMTU | persistentHandles, Signing: []protocol.SigningAlg{protocol.SigningAESGMAC}}
	m, err := c.Negotiate(durWithin(t), smbclient.Encode(offer.Request(credits)))
	if err != nil || m.Status != smbOK || m.Credits != credits {
		t.Fatalf("NEGOTIATE: %s and %d credits, %v; want STATUS_SUCCESS and %d", smbStatus(m.Status), m.Credits, err, credits)
	}
	return &smbConn{Client: c, credits: int(credits)}
}

// open connects a new session of c to sh and opens the file at path, by '\', for reading
// and writing. Each of its requests asks for the one credit it pays, so the client holds
// as many after as before.
func (c *smbConn) open(t *testing.T, sh entity.Share, path string) *smbOpen {
	t.Helper()
	return c.signedIn(t).on(t, sh).also(t, smbOpenBody(path))
}

// on is o's session with a tree of its own on sh, and no open.
func (o *smbOpen) on(t *testing.T, sh entity.Share) *smbOpen {
	t.Helper()
	other := *o
	other.tree, other.id = o.does(t, smbTreeConnect, smbTreeBody(`\\nas\`+sh.Name)).Tree, nil
	return &other
}

// signedIn is a new session on c, signed in, with no tree and no open.
func (c *smbConn) signedIn(t *testing.T) *smbOpen {
	t.Helper()
	return c.after(t, 0)
}

// after is signedIn in the place of the client's session previous, which the node ends if it
// still has it (MS-SMB2 3.3.5.5.3).
func (c *smbConn) after(t *testing.T, previous uint64) *smbOpen {
	t.Helper()
	o := &smbOpen{Session: c.NewSession(), conn: c}
	o.Previous = previous
	ntlm := gsstest.Offer{OID: gsstest.OIDNTLM, Mechanism: gsstest.NTLM(smbUser, smbPassword, "")}
	if m, err := o.SignIn(durWithin(t), gsstest.SPNEGO(ntlm)); err != nil || m.Status != smbOK {
		t.Fatalf("%s's SESSION_SETUP: %s, %v; want STATUS_SUCCESS", smbUser, smbStatus(m.Status), err)
	}
	return o
}

// also makes the open of body, an smbOpenBody, beside o, by the same session on the same
// tree.
func (o *smbOpen) also(t *testing.T, body []byte) *smbOpen {
	t.Helper()
	return o.named(o.does(t, smbCreate, body).Body)
}

// named is the open that a CREATE of o's session on o's tree made, whose reply's body is
// created.
func (o *smbOpen) named(created []byte) *smbOpen {
	const fileID = 64 // past the reply's header (MS-SMB2 2.2.14)
	other := *o
	other.id = created[fileID:][:16]
	return &other
}

// asks is a request of cmd on o's tree, not sent. It pays charge credits and asks for as
// many.
func (o *smbOpen) asks(cmd, charge uint16, body []byte) smbclient.Request {
	r := o.Request(cmd, body...)
	r.Tree, r.Charge, r.Credits = o.tree, charge, charge
	o.NextID += uint64(charge) - 1
	return r
}

// does sends a request of cmd, which must be answered a success at once, before the first
// of sends on o's connection.
func (o *smbOpen) does(t *testing.T, cmd uint16, body []byte) smbclient.Message {
	t.Helper()
	if err := o.Send(o.Encode(o.asks(cmd, 1, body))); err != nil {
		t.Fatalf("send command %#x: %v", cmd, err)
	}
	ms, err := o.Read(durWithin(t))
	if err != nil || len(ms) != 1 || ms[0].Status != smbOK {
		t.Fatalf("command %#x was answered %+v, %v; want one STATUS_SUCCESS", cmd, ms, err)
	}
	return ms[0]
}

// smbTreeBody is a TREE_CONNECT's body (MS-SMB2 2.2.9).
func smbTreeBody(unc string) []byte {
	const fixed = 8
	name := smbName(unc)
	b := make([]byte, fixed, fixed+len(name))
	b[0], b[4] = fixed+1, 64+fixed // StructureSize, PathOffset
	binary.LittleEndian.PutUint16(b[6:], uint16(len(name)))
	return append(b, name...)
}

// smbOpenBody is the body of a CREATE that opens the file at path, which must exist, to
// read and write it, shared with every other open, asking for no oplock and no context
// (MS-SMB2 2.2.13).
func smbOpenBody(path string) []byte {
	const (
		fixed         = 56
		readAndWrite  = 0x0012019F // FILE_GENERIC_READ and FILE_GENERIC_WRITE
		shareAll      = 7
		openExisting  = 1 // FILE_OPEN
		notADirectory = 0x40
		impersonation = 2
	)
	name := smbName(path)
	b := make([]byte, fixed, fixed+len(name))
	b[0] = fixed + 1
	le := binary.LittleEndian
	le.PutUint32(b[4:], impersonation)
	le.PutUint32(b[24:], readAndWrite)
	le.PutUint32(b[32:], shareAll)
	le.PutUint32(b[36:], openExisting)
	le.PutUint32(b[40:], notADirectory)
	le.PutUint16(b[44:], 64+fixed) // NameOffset
	le.PutUint16(b[46:], uint16(len(name)))
	return append(b, name...)
}

// smbReadWriteHandle is a lease's three states (MS-SMB2 2.2.13.2.8).
const smbReadWriteHandle = 0x7

// smbLeaseLevel is the oplock level of a CREATE that asks a lease, and of its reply (MS-SMB2
// 2.2.13).
const smbLeaseLevel = 0xFF

// smbContext is a create context: its name and its data (MS-SMB2 2.2.13.2).
type smbContext struct {
	name string // of four letters
	data []byte
}

// smbAsking is body, an smbOpenBody, that asks for the oplock level and names contexts.
func smbAsking(body []byte, level byte, contexts ...smbContext) []byte {
	const header, head = 64, 24 // the message's, and a context's up to its data
	le := binary.LittleEndian
	b := append(bytes.Clone(body), make([]byte, -len(body)&7)...)
	at := len(b)
	for i, c := range contexts {
		size := head + len(c.data)
		pad, next := 0, 0
		if i < len(contexts)-1 {
			pad = -size & 7
			next = size + pad
		}
		b = le.AppendUint32(b, uint32(next))
		b = append(b, 16, 0, 4, 0, 0, 0, head, 0) // where its name is, and its data
		b = le.AppendUint32(b, uint32(len(c.data)))
		b = append(append(append(b, c.name...), 0, 0, 0, 0), c.data...)
		b = append(b, make([]byte, pad)...)
	}
	b[3] = level
	le.PutUint32(b[48:], uint32(header+at))
	le.PutUint32(b[52:], uint32(len(b)-at))
	return b
}

// smbAnswered is the data of the context name in created, the body of a CREATE's reply; nil
// if it has none (MS-SMB2 2.2.14).
func smbAnswered(created []byte, name string) []byte {
	const header, contextsAt = 64, 80
	le := binary.LittleEndian
	at, n := le.Uint32(created[contextsAt:]), le.Uint32(created[contextsAt+4:])
	if n == 0 {
		return nil
	}
	for b := created[at-header:][:n]; ; b = b[le.Uint32(b):] {
		if string(b[le.Uint16(b[4:]):][:le.Uint16(b[6:])]) == name {
			return b[le.Uint16(b[10:]):][:le.Uint32(b[12:])]
		}
		if le.Uint32(b) == 0 {
			return nil
		}
	}
}

// smbLease asks all three states of a lease whose key is path.
func smbLease(path string) smbContext {
	key := smbLeaseKey(path)
	b := binary.LittleEndian.AppendUint32(key[:], smbReadWriteHandle)
	return smbContext{"RqLs", append(b, make([]byte, 12)...)} // its flags and a duration
}

// leases opens the file at path as body, an smbOpenBody of it, does, asking all three
// states of a lease whose key is path, and returns the open and the states granted.
func (o *smbOpen) leases(t *testing.T, path string, body []byte) (*smbOpen, uint32) {
	t.Helper()
	r := o.does(t, smbCreate, smbAsking(body, smbLeaseLevel, smbLease(path))).Body
	return o.named(r), smbLeased(t, path, r)
}

// smbLeased is the states of the lease whose key is path that created, the body of a CREATE's
// reply, says its open holds.
func smbLeased(t *testing.T, path string, created []byte) uint32 {
	t.Helper()
	if created[2] != smbLeaseLevel {
		t.Fatalf("a CREATE under a lease on %s was answered the oplock level %#x, want a lease", path, created[2])
	}
	lease := smbAnswered(created, "RqLs")
	if key := smbLeaseKey(path); !bytes.HasPrefix(lease, key[:]) {
		t.Fatalf("a CREATE under a lease on %s was answered the lease % x, want the key % x", path, lease, key)
	}
	return binary.LittleEndian.Uint32(lease[16:])
}

// smbLeaseKey is path as the key of a lease.
func smbLeaseKey(path string) (key [16]byte) {
	copy(key[:], path)
	return key
}

// broken reads the break of the lease whose key is path, the next message o's client is to
// be sent, and returns the states it leaves (MS-SMB2 2.2.23.2).
func (o *smbOpen) broken(t *testing.T, path string) uint32 {
	t.Helper()
	const keyAt, leftAt = 8, 28
	ms, err := o.Read(durWithin(t))
	if err != nil || len(ms) != 1 || ms[0].Command != smbOplockBreak || ms[0].ID != ^uint64(0) {
		t.Fatalf("the holder of a lease on %s was sent %+v, %v; want one break", path, ms, err)
	}
	if key := [16]byte(ms[0].Body[keyAt:]); key != smbLeaseKey(path) {
		t.Fatalf("a break of the lease % x, want %s's", key, path)
	}
	return binary.LittleEndian.Uint32(ms[0].Body[leftAt:])
}

// smbName is s in UTF-16LE.
func smbName(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

// smbWriteBody is the body of a WRITE of p at off through id, written through to stable
// storage before its reply where through is set (MS-SMB2 2.2.21).
func smbWriteBody(id []byte, off uint64, p []byte, through bool) []byte {
	const fixed, writeThrough = 48, 1
	b := make([]byte, fixed, fixed+len(p))
	b[0], b[2] = fixed+1, 64+fixed // StructureSize, DataOffset
	binary.LittleEndian.PutUint32(b[4:], uint32(len(p)))
	binary.LittleEndian.PutUint64(b[8:], off)
	copy(b[16:], id)
	if through {
		b[44] = writeThrough
	}
	return append(b, p...)
}

// smbSent is a request on its way: what the client reads for it, up to its final reply.
type smbSent struct {
	name    string        // its command's
	at      time.Time     // just before it was sent
	pending chan struct{} // closed at its first interim reply
	granted uint16        // the credits of that reply, once pending is closed
	final   chan smbFinal // its final reply, once
	f       smbFinal      // the reading goroutine's
}

// smbSlow is how long a request runs before the server says it still does (RFC 20 §4.6). One
// that is held is told so at once.
const smbSlow = time.Second

// smbFinal is how a request ended.
type smbFinal struct {
	status   uint32
	credits  uint16 // what its final reply grants
	body     []byte // the reply's
	interims int    // the interim replies before it
	slow     bool   // the first of those is the one a request gets that takes long, and no hold's
	err      error
}

func (f smbFinal) String() string {
	if f.err != nil {
		return f.err.Error()
	}
	return fmt.Sprintf("%s after %d interim replies", smbStatus(f.status), f.interims)
}

// writes sends a WRITE of p at off, as smbWriteBody has it, which pays a credit for each
// 64 KiB.
func (o *smbOpen) writes(t *testing.T, off uint64, p []byte, through bool) *smbSent {
	t.Helper()
	const perCredit = 64 << 10
	return o.sends(t, smbWrite, uint16((len(p)-1)/perCredit+1), smbWriteBody(o.id, off, p, through))
}

// flushes sends a FLUSH of o's file (MS-SMB2 2.2.17).
func (o *smbOpen) flushes(t *testing.T) *smbSent {
	t.Helper()
	const size = 24
	return o.sends(t, smbFlush, 1, append([]byte{size, 0, 0, 0, 0, 0, 0, 0}, o.id...))
}

// sends sends a request of cmd, which pays charge credits, as many as the client must hold
// for it, and asks for as many.
func (o *smbOpen) sends(t *testing.T, cmd, charge uint16, body []byte) *smbSent {
	t.Helper()
	c, r := o.conn, o.asks(cmd, charge, body)
	msg := o.Encode(r)
	s := &smbSent{name: smbCommand(cmd), at: time.Now(), pending: make(chan struct{}), final: make(chan smbFinal, 1)}
	c.mu.Lock()
	first, held, broken := c.sent == nil, c.credits, c.broken
	if first {
		c.sent = map[uint64]*smbSent{}
	}
	c.sent[r.ID] = s
	c.credits -= int(charge)
	c.mu.Unlock()
	if broken != nil || held < int(charge) {
		t.Fatalf("command %#x pays %d credits: the client holds %d, its connection ended with %v", cmd, charge, held, broken)
	}
	if first {
		go c.reads(context.WithoutCancel(t.Context())) // which may be a subtest's: the connection's end ends it
	}
	if err := o.Send(msg); err != nil {
		t.Fatalf("send command %#x: %v", cmd, err)
	}
	return s
}

// balance is the credits the client holds.
func (c *smbConn) balance() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.credits
}

// reads hands each reply to its request until the connection ends, or a reply is no
// request's, which ends every request still on its way.
func (c *smbConn) reads(ctx context.Context) {
	for {
		ms, err := c.Read(ctx)
		c.mu.Lock()
		for i := 0; err == nil && i < len(ms); i++ {
			err = c.takesLocked(ms[i])
		}
		if err != nil {
			c.broken = err
			for _, s := range c.sent {
				s.final <- smbFinal{err: err}
			}
			clear(c.sent)
		}
		c.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// takesLocked hands m to its request. The caller has c.mu.
func (c *smbConn) takesLocked(m smbclient.Message) error {
	s := c.sent[m.ID]
	if s == nil {
		return fmt.Errorf("a reply to message %d, which waits for none: %+v", m.ID, m)
	}
	c.credits += int(m.Credits)
	if m.Status == smbPending {
		if s.f.interims++; s.f.interims == 1 {
			s.f.slow = time.Since(s.at) >= smbSlow
			s.granted = m.Credits
			close(s.pending)
		}
		return nil
	}
	delete(c.sent, m.ID)
	s.f.status, s.f.credits, s.f.body = m.Status, m.Credits, m.Body
	s.final <- s.f
	return nil
}
