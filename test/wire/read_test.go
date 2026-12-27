// Package wire compares what two SMB servers put on the wire: a script of requests is run
// against each, both runs are captured, and the captures are compared field by field, request by
// request (RFC 20 §8). Every file is a test file, since nothing but go test uses it.
package wire

import (
	"compress/gzip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A node is one element of tshark's PDML: a protocol, a field, or a group with no name.
//
// decision: the reader takes PDML, not tshark's JSON, which writes a field that occurs twice as
// one key twice, so a decoder keeps the last alone. Withdraw it for a form that keeps every
// field, in its order.
type node struct {
	XMLName  xml.Name
	Name     string  `xml:"name,attr"`
	Show     string  `xml:"show,attr"`
	ShowName string  `xml:"showname,attr"`
	Value    string  `xml:"value,attr"` // the field's bytes, in hex
	Unmasked string  `xml:"unmaskedvalue,attr"`
	Size     string  `xml:"size,attr"`
	Nodes    []*node `xml:",any"`
}

// child is the node called name right under n, or nil.
func (n *node) child(name string) *node {
	for _, k := range n.Nodes {
		if k.Name == name {
			return k
		}
	}

	return nil
}

// find is the first node called name anywhere under n, or nil.
func (n *node) find(name string) *node {
	for _, k := range n.Nodes {
		if k.Name == name {
			return k
		}

		if f := k.find(name); f != nil {
			return f
		}
	}

	return nil
}

// show is what tshark shows for the field called name under n, or "".
func (n *node) show(name string) string {
	if f := n.find(name); f != nil {
		return f.Show
	}

	return ""
}

// The SMB2 commands, status and MessageId the reader tells messages apart by (MS-SMB2 2.2.1).
const (
	cmdQueryDirectory = 0x0e
	cmdOplockBreak    = 0x12
	statusPending     = 0x103
	statusOverflow    = 0x80000005
	unsolicited       = 1<<64 - 1
)

// A message is one SMB2 message of a capture.
type message struct {
	frame   string
	conn    int
	body    *node
	id, cmd uint64
	reply   bool
	async   bool
	status  uint64   // a reply's
	is      string   // the status as tshark shows it, or inSMB1
	granted uint64   // a reply's credits
	aid     *node    // its async ID, in an asynchronous reply
	after   *message // the message it follows in a compounded chain
}

// A capture is the SMB2 messages of one run, in the order they were sent, and the connections the
// server closed, each by its place among those that carry SMB2.
type capture struct {
	messages []*message
	closed   map[int]bool
}

// decode reads the packets of what tshark -T pdml printed.
func decode(r io.Reader) ([]*node, error) {
	var doc struct {
		Packets []*node `xml:"packet"`
	}
	if err := xml.NewDecoder(r).Decode(&doc); err != nil {
		return nil, fmt.Errorf("what tshark printed: %w", err)
	}

	return doc.Packets, nil
}

// gather takes the SMB2 messages out of a run's packets. A message tshark could not read whole,
// or left encrypted, is an error: compared, it would hide what it holds.
func gather(packets []*node) (*capture, error) {
	c := &capture{closed: map[int]bool{}}
	conns := map[string]int{} // by tshark's stream
	ports := map[int]string{} // the server's
	ended := map[int]bool{}   // by either side

	for _, p := range packets {
		stream := p.show("tcp.stream")
		from := p.show("tcp.srcport")

		messages, err := split(p)
		if err != nil {
			return nil, err
		}

		if len(messages) > 0 {
			if _, ok := conns[stream]; !ok {
				conns[stream] = len(conns)
			}
		}

		conn, ok := conns[stream]
		if !ok {
			continue // another connection than the script's
		}

		for _, m := range messages {
			m.conn = conn

			ports[conn] = from
			if !m.reply {
				ports[conn] = p.show("tcp.dstport")
			}
		}

		c.messages = append(c.messages, messages...)

		if set(p.show("tcp.flags.fin")) || set(p.show("tcp.flags.reset")) {
			c.closed[conn] = c.closed[conn] || !ended[conn] && from == ports[conn]
			ended[conn] = true
		}
	}

	return c, nil
}

// set reports whether a flag tshark shows as show is set.
func set(show string) bool { return show == "True" || show == "1" }

// cut reports whether p is a reply that ends where the room for it did. tshark shows the fields that
// are whole, and calls the one that is not malformed.
func cut(p *node) bool {
	status, err := strconv.ParseUint(p.show("smb2.nt_status"), 0, 64)

	return err == nil && status == statusOverflow
}

// split is the SMB2 messages of one packet, a compounded chain's linked.
func split(p *node) ([]*message, error) {
	const malformed, short = "_ws.malformed", "_ws.short"

	frame := p.show("num")
	for _, bad := range []string{malformed, short} {
		if p.find(bad) != nil && (bad != malformed || !cut(p)) {
			return nil, fmt.Errorf("frame %s: tshark could not read it whole (%s)", frame, bad)
		}
	}

	var (
		ms     []*message
		before *message
	)

	for _, proto := range p.Nodes {
		if proto.Name == "smb" {
			// SMB1's NEGOTIATE, which takes the place of the first SMB2 one, or its reply.
			ms = append(ms, &message{frame: frame, body: proto, reply: set(proto.show("smb.flags.response")), is: inSMB1})
		}
	}

	found, err := bodies(p)
	if err != nil {
		return nil, fmt.Errorf("frame %s: %w", frame, err)
	}

	for _, body := range found {
		m := &message{frame: frame, body: body, after: before}

		next, err := m.header()
		if err != nil {
			return nil, fmt.Errorf("frame %s: %w", frame, err)
		}

		ms = append(ms, m)

		before = nil
		if next != 0 {
			before = m
		}
	}

	return ms, nil
}

// bodies is the SMB2 messages right under n. Those that came encrypted tshark puts, once it has
// decrypted them, inside the one that carried them.
func bodies(n *node) ([]*node, error) {
	var found []*node

	for _, k := range n.Nodes {
		if k.Name != "smb2" {
			continue
		}

		if k.find("smb2.header.transform.signature") == nil {
			found = append(found, k)
			continue
		}

		before := len(found)

		for _, data := range k.Nodes {
			inside, err := bodies(data)
			if err != nil {
				return nil, err
			}

			found = append(found, inside...)
		}

		if len(found) == before {
			return nil, errors.New("a message is left encrypted")
		}
	}

	return found, nil
}

// header reads m's SMB2 header, and answers its NextCommand.
func (m *message) header() (next uint64, err error) {
	m.reply = set(m.body.show("smb2.flags.response"))
	m.async = set(m.body.show("smb2.flags.async"))

	fields := map[string]*uint64{"smb2.msg_id": &m.id, "smb2.cmd": &m.cmd, "smb2.chain_offset": &next}
	if m.reply {
		fields["smb2.nt_status"], fields["smb2.credits.granted"] = &m.status, &m.granted
		m.is, m.aid = text(m.body.find("smb2.nt_status")), m.body.find("smb2.aid")
	}

	for name, to := range fields {
		if *to, err = strconv.ParseUint(m.body.show(name), 0, 64); err != nil {
			return 0, fmt.Errorf("the header's %s: %w", name, err)
		}
	}

	return next, nil
}

// A step is what the comparison knows of one request of a script.
type step struct {
	name string
	// conn is the connection it is sent on, by its place among the script's.
	conn int
	id   uint64 // its MessageId
	// unsent is set where the run did not send it, as an earlier step did not get what it needs.
	unsent bool
	// opening is set where its replies are compared by their status alone.
	opening bool
	// waits is set where the server is expected to answer at first with an interim response.
	waits bool
	// breaks are the connections on which it makes the server send a break.
	breaks []int
	// trails is set where those breaks hold nothing back, so that one may come after the response.
	trails bool
	// lists is the step that began the listing this one goes on with.
	lists string
}

// A run is a step with what a capture holds of it. Its request is nil if it was not sent.
type run struct {
	step
	request, interim, reply *message
	came                    []*message // the breaks, by their place in step.breaks
	put                     uint64     // credits granted by interim responses left out
	head                    int        // the first step of its compounded chain, or itself
	closed                  bool       // the server closed the connection in place of a reply
	entries                 []*node    // of its page of a listing
}

// match gives each message of c to the step it belongs to, in the order they came, and answers what
// the server sent that belongs to none. A request that is no step's, or a step with no request, is an error: the
// capture is not of this script, or not whole.
func match(c *capture, steps []step) (runs []*run, extra []*message, err error) {
	for i, s := range steps {
		runs = append(runs, &run{step: s, came: make([]*message, len(s.breaks)), head: i})
	}

	of := map[*message]int{}

	for _, m := range c.messages {
		if m.reply {
			if !slices.ContainsFunc(runs, func(r *run) bool { return r.take(m) }) {
				extra = append(extra, m)
			}

			continue
		}

		i := slices.IndexFunc(runs, func(r *run) bool {
			return r.request == nil && !r.unsent && r.conn == m.conn && r.id == m.id
		})
		if i < 0 {
			return nil, nil, fmt.Errorf("frame %s: the request with MessageId %d is no step's", m.frame, m.id)
		}

		runs[i].request, of[m] = m, i
		if m.after != nil {
			runs[i].head = runs[of[m.after]].head
		}
	}

	for _, r := range runs {
		if r.request == nil && !r.unsent {
			return nil, nil, fmt.Errorf("step %s: its request is not in the capture", r.name)
		}

		r.closed = r.request != nil && r.reply == nil && c.closed[r.conn]
	}

	return runs, extra, nil
}

// take keeps m if it is a message r still waits for: none before its request, and none after its
// final response. A break that comes then did not hold the request back, as it had to.
func (r *run) take(m *message) bool {
	isBreak := m.cmd == cmdOplockBreak && m.id == unsolicited
	if r.request == nil || r.reply != nil && (!isBreak || !r.trails) {
		return false
	}

	if isBreak {
		for i, conn := range r.breaks {
			if conn == m.conn && r.came[i] == nil {
				r.came[i] = m
				return true
			}
		}

		return false
	}

	if r.conn != m.conn || r.id != m.id || r.request.cmd != m.cmd {
		return false
	}

	switch pending := m.async && m.status == statusPending; {
	case !pending:
		r.reply = m
	case !r.waits:
		r.put += m.granted
	case r.interim == nil:
		r.interim = m
	default:
		return false
	}

	return true
}

// scripts are the steps of the pieces of Samba's captures in testdata/pdml.
var scripts = map[string][]step{
	"session": {{name: "sign-in", id: 1}, {name: "negotiate", conn: 1}},
	"open": {
		{name: "create-a", id: 7}, {name: "write", id: 8}, {name: "close-a", id: 9},
		{name: "create-b", id: 10}, {name: "info", id: 11}, {name: "read", id: 12}, {name: "close-b", id: 13},
	},
	"creates":  {{name: "missing", id: 4}, {name: "made", id: 11}},
	"contexts": {{name: "create", id: 5}},
	"chain":    {{name: "create", id: 5}, {name: "close", id: 6}},
	"lease": {
		{name: "open-a", id: 5}, {name: "open-b", id: 6, waits: true, breaks: []int{0}},
		{name: "open-c", id: 7}, {name: "close-c", id: 8}, {name: "acknowledge", id: 9},
	},
	"cancel":     {{name: "lock", id: 10, waits: true}, {name: "cancel", id: 10}},
	"listing":    {{name: "list", id: 29}, {name: "end", id: 157, lists: "list"}},
	"volume":     {{name: "volume", id: 5}, {name: "size", id: 6}},
	"descriptor": {{name: "descriptor", id: 5}},
	"smb1":       {{name: "smb1"}, {name: "smb2", id: 1}},
}

// piece is the packets of one of the pieces.
func piece(t *testing.T, name string) []*node {
	t.Helper()

	packets, err := decode(open(t, name))
	if err != nil {
		t.Fatal(err)
	}

	return packets
}

// open is what tshark printed of one of the pieces.
func open(t *testing.T, name string) io.Reader {
	t.Helper()

	f, err := os.Open(filepath.Join("testdata", "pdml", name+".pdml.gz"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = f.Close() })

	pdml, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}

	return pdml
}

// frame is the place in packets of the frame that has number in its capture.
func frame(t *testing.T, packets []*node, number string) int {
	t.Helper()

	i := slices.IndexFunc(packets, func(p *node) bool { return p.show("num") == number })
	if i < 0 {
		t.Fatalf("no frame %s", number)
	}

	return i
}

// field is the first field called name under n.
func field(t *testing.T, n *node, name string) *node {
	t.Helper()

	f := n.find(name)
	if f == nil {
		t.Fatalf("no field %s", name)
	}

	return f
}

// transcribed is the transcript of packets by steps.
func transcribed(t *testing.T, packets []*node, steps []step) transcript {
	t.Helper()

	tr, err := transcribe(packets, steps)
	if err != nil {
		t.Fatal(err)
	}

	return tr
}

// A capture that can't be compared whole is an error. Catches one read as far as it goes: a
// message tshark gave up on, one it had no key for, one of another script, one that lost a frame,
// or output cut short, each of which would compare equal to another one like it.
func TestReadRefuses(t *testing.T) {
	create := []step{{name: "create", id: 7}}

	for name, c := range map[string]struct {
		piece string
		steps []step
		cut   int64
		want  string
	}{
		"a malformed message":        {"malformed", create, 0, "could not read it whole"},
		"an encrypted message":       {"encrypted", create, 0, "left encrypted"},
		"a request of no step":       {"open", scripts["open"][:6], 0, "MessageId 13 is no step's"},
		"a step with no request":     {"open", append(slices.Clone(scripts["open"]), step{name: "more", id: 14}), 0, "step more"},
		"output that ends too early": {"open", scripts["open"], 20000, "what tshark printed"},
	} {
		t.Run(name, func(t *testing.T) {
			pdml := open(t, c.piece)
			if c.cut > 0 {
				pdml = io.LimitReader(pdml, c.cut)
			}

			if _, err := read(pdml, c.steps); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("read: %v, want an error saying %q", err, c.want)
			}
		})
	}
}

// A reply that filled the room for it is compared as far as it goes. Catches one refused with the
// captures that are bad, and a capture cut by itself that passes with it.
func TestACutReply(t *testing.T) {
	steps := []step{{name: "create", id: 7}}
	ps := piece(t, "malformed")

	status := field(t, ps[1], "smb2.nt_status")
	status.Show, status.ShowName = "0x80000005", "NT Status: "+overflow

	if got := transcribed(t, ps, steps).answer("create"); got != overflow {
		t.Errorf("the reply is %s, want %s", got, overflow)
	}

	field(t, ps[1], "_ws.malformed").Name = "_ws.short"

	if _, err := transcribe(ps, steps); err == nil || !strings.Contains(err.Error(), "could not read it whole") {
		t.Errorf("transcribe: %v, want an error for a frame the capture holds a part of", err)
	}
}

// A message tshark decrypted is read as if it had come plain. Catches one left out, which no
// comparison would miss on either side.
func TestADecryptedMessage(t *testing.T) {
	steps := []step{{name: "create", id: 7}}
	plain := piece(t, "open")[:2]
	reply := plain[1].child("smb2")

	sealed := piece(t, "encrypted")
	i := slices.IndexFunc(sealed[1].child("smb2").Nodes, func(n *node) bool { return n.find("smb2.header.transform.enc_data") != nil })
	sealed[1].child("smb2").Nodes[i].Nodes = []*node{reply}

	if ds := compare(transcribed(t, plain, steps), transcribed(t, sealed, steps)); len(ds) > 0 {
		t.Errorf("they differ: %+v", ds)
	}
}

// A message left encrypted is an error whatever comes with it. Catches one taken for read, as the
// plain one after it in the packet is.
func TestAnEncryptedMessageBeforeAPlainOne(t *testing.T) {
	ps := piece(t, "encrypted")
	ps[1].Nodes = append(ps[1].Nodes, piece(t, "open")[1].child("smb2"))

	if _, err := transcribe(ps, []step{{name: "create", id: 7}}); err == nil || !strings.Contains(err.Error(), "left encrypted") {
		t.Errorf("transcribe: %v, want an error for a message left encrypted", err)
	}
}

// A client may begin with a NEGOTIATE in SMB1, which counts as MessageId 0, and the server answers
// it in SMB2, or in SMB1 that it serves none of the dialects. Catches such a request that is no
// step's, and a refusal in SMB1 told as no answer at all.
func TestSMB1(t *testing.T) {
	steps := scripts["smb1"]
	if got := transcribed(t, piece(t, "smb1"), steps).answer("smb1"); got != success {
		t.Errorf("the reply in SMB2 is %s, want %s", got, success)
	}

	packets, refusal := piece(t, "smb1"), field(t, piece(t, "smb1")[0], "smb")
	put(t, refusal, "smb.flags.response", "True", "1")

	reply := packets[1]
	reply.Nodes[slices.Index(reply.Nodes, field(t, reply, "smb2"))] = refusal

	if got := transcribed(t, packets, steps).answer("smb1"); got != inSMB1 {
		t.Errorf("the reply in SMB1 is %s, want %s", got, inSMB1)
	}
}

// A reply the client read has to be in the capture. Catches a capture that lost it, compared as
// though the server had not answered.
func TestALostReply(t *testing.T) {
	for name, is := range map[string]struct {
		piece string
		steps []step
		bad   bool
	}{
		"kept":   {"open", scripts["open"], false},
		"closed": {"closed", []step{{name: "create-a", id: 7}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if err := transcribed(t, piece(t, is.piece), is.steps).holds([]string{"create-a"}); (err != nil) != is.bad {
				t.Errorf("holds: %v, want an error: %t", err, is.bad)
			}
		})
	}
}
