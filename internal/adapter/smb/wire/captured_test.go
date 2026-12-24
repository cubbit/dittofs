package wire

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// flagSigned is the header's SIGNED flag (MS-SMB2 2.2.1.1).
const flagSigned = 0x00000008

// commandSessionSetup is SESSION_SETUP (MS-SMB2 2.2.1.2), whose first request
// names no session and whose reply names the new one.
const commandSessionSetup = 0x0001

// sambaAreas are the areas test/pcap-corpus/smb-record.sh records, one per
// group of commands. An area with a reason is not recorded: it has no golden
// file, and its reason says why.
var sambaAreas = map[string]string{
	"session": "", // NEGOTIATE, SESSION_SETUP, LOGOFF, ECHO
	"tree":    "", // TREE_CONNECT, TREE_DISCONNECT, RPC over IPC$
	"io":      "", // CREATE, READ, WRITE, FLUSH, CLOSE
	"info":    "", // QUERY_DIRECTORY, QUERY_INFO, SET_INFO
	"lease":   "", // leases, oplocks, OPLOCK_BREAK
	"durable": "", // durable handles, reconnect, replay, app instance ids
	"lock":    "", // LOCK, CANCEL, CHANGE_NOTIFY
	"sd":      "", // security descriptors
	"ioctl":   "", // IOCTL
}

// Every message cut from Samba's captures is one SMB2 message, a chain
// included, and a reply answers the request cut beside it; every area
// recorded has both, and a signed message among them.
func TestSambaCaptures(t *testing.T) {
	for _, p := range checkSambaCaptures("testdata/golden", sambaAreas) {
		t.Error(p)
	}
}

// checkSambaCaptures checks every samba-<area>-<what>.hex in dir and returns
// what is wrong with them. <what> ends in -request, in -reply, whose request
// is cut beside it, or in -notification, a message the server sends unasked.
func checkSambaCaptures(dir string, areas map[string]string) []string {
	var bad []string
	fail := func(format string, a ...any) { bad = append(bad, fmt.Sprintf(format, a...)) }

	files, err := filepath.Glob(filepath.Join(dir, "samba-*.hex"))
	if err != nil || len(files) == 0 {
		return []string{fmt.Sprintf("no samba-*.hex file in %s (%v)", dir, err)}
	}
	type seen struct{ request, reply, signed bool }
	got := map[string]*seen{}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".hex")
		area, what, _ := strings.Cut(strings.TrimPrefix(name, "samba-"), "-")
		reason, known := areas[area]
		if !known {
			fail("%s: no area of the corpus in its name", name)
			continue
		}
		if reason != "" {
			fail("%s: its area is listed as not recorded: %s", name, reason)
			continue
		}
		s := got[area]
		if s == nil {
			s = &seen{}
			got[area] = s
		}
		heads, err := chain(f)
		if err != nil {
			fail("%s: %v", name, err)
			continue
		}
		for _, h := range heads {
			s.signed = s.signed || h.Flags()&flagSigned != 0
		}
		reply := heads[0].Flags()&FlagServerToRedir != 0
		switch {
		case strings.HasSuffix(what, "-request"):
			s.request = true
			if reply {
				fail("%s: a server's message", name)
			}
		case strings.HasSuffix(what, "-reply"):
			s.reply = true
			asked, err := chain(strings.TrimSuffix(f, "-reply.hex") + "-request.hex")
			if err != nil {
				fail("%s: its request: %v", name, err)
				continue
			}
			// A chain's members may be answered in messages of their own, so
			// a reply answers one of its request's members, and each member of
			// a chained reply does.
			if slices.ContainsFunc(heads, func(r *Header) bool {
				return !slices.ContainsFunc(asked, func(q *Header) bool { return answers(r, q) })
			}) {
				fail("%s: not a reply to the request beside it", name)
			}
		case strings.HasSuffix(what, "-notification"):
			if !reply || heads[0].MessageID() != ^uint64(0) {
				fail("%s: not a message the server sends unasked", name)
			}
		default:
			fail("%s: neither a request, a reply nor a notification", name)
		}
	}
	for area, reason := range areas {
		s := got[area]
		switch {
		case reason != "":
		case s == nil:
			fail("area %s has no golden file", area)
		default:
			if !s.request || !s.reply {
				fail("area %s: a request %v, a reply %v, want both", area, s.request, s.reply)
			}
			if !s.signed {
				fail("area %s has no signed message", area)
			}
		}
	}
	slices.Sort(bad)
	return bad
}

// answers reports whether r is a reply to q: a server's message of q's command
// and message ID, naming q's session. A related member may name none, all ones,
// and a session's first SESSION_SETUP names 0 and is answered with the new one:
// two of those, each the first of its connection, differ in nothing a header
// holds, so their replies swapped are not told apart.
func answers(r, q *Header) bool {
	if r.Flags()&FlagServerToRedir == 0 || r.MessageID() != q.MessageID() || r.Command() != q.Command() {
		return false
	}
	switch q.SessionID() {
	case r.SessionID():
		return true
	case 0:
		return q.Command() == commandSessionSetup
	case ^uint64(0):
		return q.Flags()&FlagRelatedOperations != 0
	}
	return false
}

// chain returns the header of each member of the message in the golden file
// path.
func chain(path string) ([]*Header, error) {
	msg, err := decodeGolden(path)
	if err != nil {
		return nil, err
	}
	var heads []*Header
	for off := 0; ; {
		h, err := DecodeHeader(msg, off)
		if err != nil {
			return nil, err
		}
		heads = append(heads, h)
		if h.NextCommand() == 0 {
			return heads, nil
		}
		off += int(h.NextCommand())
	}
}

// Each way a set of golden files can be wrong is reported, and a set with
// nothing wrong is not.
func TestSambaCaptureCheckReports(t *testing.T) {
	const signed = flagSigned
	msg := func(command uint16, id uint64, flags uint32) string {
		h := make([]byte, HeaderLen)
		binary.LittleEndian.PutUint32(h[offProtocolID:], ProtocolSMB2)
		binary.LittleEndian.PutUint16(h[offStructureSize:], HeaderLen)
		binary.LittleEndian.PutUint16(h[offCommand:], command)
		binary.LittleEndian.PutUint32(h[offFlags:], flags)
		binary.LittleEndian.PutUint64(h[offMessageID:], id)
		return hex.EncodeToString(h)
	}
	// of is the message m under session.
	of := func(session, m string) string { return m[:2*offSessionID] + session + m[2*offSessionID+len(session):] }
	// chained is two messages as one chain, and cut the same without its
	// second member.
	first := msg(5, 4, signed)
	cut := first[:2*offNextCommand] + "40000000" + first[2*offNextCommand+8:]
	chained := cut + msg(8, 5, signed)
	reply := msg(5, 4, signed|FlagServerToRedir)
	replies := reply[:2*offNextCommand] + "40000000" + reply[2*offNextCommand+8:]
	good := map[string]string{
		"samba-io-read-request":       msg(8, 4, signed),
		"samba-io-read-reply":         msg(8, 4, signed|FlagServerToRedir),
		"samba-io-break-notification": msg(18, ^uint64(0), FlagServerToRedir),
		"codec-of-another-source":     "00",
	}
	areas := map[string]string{"io": "", "quota": "the fixture sets none"}
	for _, c := range []struct {
		name   string
		change map[string]string // files put in place of good's, "" for one left out
		want   string            // a report expected, "" for none
	}{
		{"nothing wrong", nil, ""},
		{"a reply to a chain's second member", map[string]string{"samba-io-read-request": chained, "samba-io-read-reply": msg(8, 5, FlagServerToRedir)}, ""},
		{"no file at all", map[string]string{"samba-io-read-request": "", "samba-io-read-reply": "", "samba-io-break-notification": ""}, "no samba-*.hex file"},
		{"the direct-TCP header left on", map[string]string{"samba-io-read-request": "00000040" + msg(8, 4, signed)}, "samba-io-read-request: "},
		{"another protocol's message", map[string]string{"samba-io-read-request": strings.Repeat("80", 64)}, "samba-io-read-request: "},
		{"a chain cut short", map[string]string{"samba-io-read-request": cut}, "samba-io-read-request: "},
		{"no reply", map[string]string{"samba-io-read-reply": ""}, "area io: a request true, a reply false"},
		{"no request", map[string]string{"samba-io-read-request": "", "samba-io-read-reply": ""}, "area io: a request false, a reply false"},
		{"a reply to another message", map[string]string{"samba-io-read-reply": msg(8, 5, signed|FlagServerToRedir)}, "samba-io-read-reply: not a reply"},
		{"a reply to another command", map[string]string{"samba-io-read-reply": msg(9, 4, signed|FlagServerToRedir)}, "samba-io-read-reply: not a reply"},
		{"a reply that names its new session", map[string]string{
			"samba-io-setup-request": msg(commandSessionSetup, 1, 0), "samba-io-setup-reply": of("02", msg(commandSessionSetup, 1, signed|FlagServerToRedir)),
		}, ""},
		{"a reply that names a session its request does not", map[string]string{"samba-io-read-reply": of("02", msg(8, 4, signed|FlagServerToRedir))}, "samba-io-read-reply: not a reply"},
		{"a reply to a related member that names no session", map[string]string{
			"samba-io-read-request": cut + of("ffffffffffffffff", msg(8, 5, signed|FlagRelatedOperations)),
			"samba-io-read-reply":   of("02", msg(8, 5, signed|FlagServerToRedir)),
		}, ""},
		{"a reply to an unrelated request that names all ones", map[string]string{
			"samba-io-read-request": of("ffffffffffffffff", msg(8, 4, signed)), "samba-io-read-reply": of("02", msg(8, 4, signed|FlagServerToRedir)),
		}, "samba-io-read-reply: not a reply"},
		{"a chained reply whose second member answers nothing", map[string]string{
			"samba-io-read-request": chained, "samba-io-read-reply": replies + msg(8, 6, FlagServerToRedir),
		}, "samba-io-read-reply: not a reply"},
		{"a chained reply", map[string]string{"samba-io-read-request": chained, "samba-io-read-reply": replies + msg(8, 5, FlagServerToRedir)}, ""},
		{"a reply to another session's request", map[string]string{
			"samba-io-read-request": of("01", msg(8, 4, signed)), "samba-io-read-reply": of("02", msg(8, 4, signed|FlagServerToRedir)),
		}, "samba-io-read-reply: not a reply"},
		{"a request cut as a reply", map[string]string{"samba-io-read-reply": msg(8, 4, signed)}, "samba-io-read-reply: not a reply"},
		{"a reply cut as a request", map[string]string{"samba-io-read-request": msg(8, 4, signed|FlagServerToRedir)}, "samba-io-read-request: a server's"},
		{"an answer cut as a notification", map[string]string{"samba-io-break-notification": msg(18, 7, FlagServerToRedir)}, "samba-io-break-notification: not a message"},
		{"nothing signed", map[string]string{"samba-io-read-request": msg(8, 4, 0), "samba-io-read-reply": msg(8, 4, FlagServerToRedir)}, "area io has no signed message"},
		{"a file of an area not recorded", map[string]string{"samba-quota-get-request": msg(16, 9, signed)}, "samba-quota-get-request: its area is listed as not recorded"},
		{"a file of no area", map[string]string{"samba-ioo-read-request": msg(8, 4, signed)}, "samba-ioo-read-request: no area"},
		{"a name that says neither", map[string]string{"samba-io-read": msg(8, 4, signed)}, "samba-io-read: neither"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			files := maps.Clone(good)
			maps.Copy(files, c.change)
			for n, s := range files {
				if s == "" {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, n+".hex"), []byte(s), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got := checkSambaCaptures(dir, areas)
			if c.want == "" && len(got) != 0 {
				t.Errorf("reported %q, want nothing", got)
			}
			if c.want != "" && !slices.ContainsFunc(got, func(p string) bool { return strings.HasPrefix(p, c.want) }) {
				t.Errorf("reported %q, want %q", got, c.want)
			}
		})
	}
	// An area with no file at all, beside one that has its own.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "samba-io-read-request.hex"), []byte(msg(8, 4, signed)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := checkSambaCaptures(dir, map[string]string{"io": "", "lock": ""}); !slices.Contains(got, "area lock has no golden file") {
		t.Errorf("reported %q, want area lock's missing files", got)
	}
}
