package wire

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// What a part of a run is, besides the status of a reply.
const (
	absent  = "absent"
	present = "present"
	sent    = "sent"
	unsent  = "not sent"
	closed  = "closed"
	inSMB1  = "a reply in SMB1"
)

// A part is one thing a run holds of a step: its request, a response, a break, the credits
// granted for it, or the entries of the listing it ends.
type part struct {
	path, step string
	is         string // a status, or one of the words above; "" is not to be compared
	lines      []line
	header     int      // how many of the lines, the first ones, are the message's header
	pages      []string // the steps a listing took
}

func (p part) at() string { return p.path }

// A transcript is a run of a script: its parts, in the order of the steps.
type transcript []part

// answer is what the step called name was answered.
func (t transcript) answer(name string) string {
	i := slices.IndexFunc(t, func(p part) bool { return p.path == name+"/reply" })
	if i < 0 {
		return absent
	}

	return t[i].is
}

// holds is an error unless t has a reply to each of steps, those whose reply the client read.
func (t transcript) holds(steps []string) error {
	for _, s := range steps {
		if is := t.answer(s); is == absent || is == closed {
			return fmt.Errorf("a bad capture: the client read a reply to %s, which is not in it", s)
		}
	}

	return nil
}

// astray is what the server did not do as the steps have it, beside its statuses, by step: an
// interim response or a break that did not come, and a message that is no step's.
func (t transcript) astray() map[string][]string {
	off := map[string][]string{}

	for _, p := range t {
		switch what := strings.TrimPrefix(p.path, p.step+"/"); {
		case p.step == "unexpected":
			off[p.step] = append(off[p.step], fmt.Sprintf("the reference sent a %s that no step expects", what))
		case p.is == absent && (what == "interim" || strings.HasPrefix(what, "break")):
			off[p.step] = append(off[p.step], fmt.Sprintf("the reference sent no %s", what))
		}
	}

	return off
}

// read is the transcript of a run by steps, from what tshark -T pdml printed of its capture.
func read(pdml io.Reader, steps []step) (transcript, error) {
	packets, err := decode(pdml)
	if err != nil {
		return nil, err
	}

	return transcribe(packets, steps)
}

// transcribe is the transcript of a run by steps, from its packets.
func transcribe(packets []*node, steps []step) (transcript, error) {
	c, err := gather(packets)
	if err != nil {
		return nil, err
	}

	runs, extra, err := match(c, steps)
	if err != nil {
		return nil, err
	}

	t := transcriber{writer: writer{tokens: tokens{}}, runs: runs}
	for i := range runs {
		t.step(i)
	}

	for _, m := range extra {
		what := "reply"
		if m.cmd == cmdOplockBreak && m.id == unsolicited {
			what = "break"
		}

		t.part("unexpected", what, m)
	}

	return t.parts, nil
}

// A transcriber writes the parts of a run.
type transcriber struct {
	writer writer
	runs   []*run
	parts  transcript
}

// step writes the parts of the i'th step.
func (t *transcriber) step(i int) {
	r, first := t.runs[i], len(t.parts)
	if r.opening {
		defer func() { t.parts[first:].outline() }()
	}

	if r.unsent {
		t.parts = append(t.parts, part{path: r.name + "/request", step: r.name, is: unsent})
		return
	}

	t.part(r.name, "request", r.request)

	for _, m := range r.came {
		t.part(r.name, "break", m)
	}

	if r.waits {
		t.part(r.name, "interim", r.interim)
		t.credits(r.name+"/interim", r.name, r.interim)
	}

	if r.reply != nil && r.reply.async {
		r.reply.answerAtOnce(r.request)
	}

	t.part(r.name, "reply", r.reply)

	if r.reply == nil && r.closed {
		t.parts[len(t.parts)-1].is = closed
	}

	if r.waits {
		// Without the interim response, which is a difference already, the final one has other
		// credits to grant and no async ID to repeat.
		final := r.reply
		if r.interim == nil {
			final = nil
		}

		t.asyncID(r.name+"/reply", r.name, final)
		t.credits(r.name+"/reply", r.name, final)
	}

	if r.head == i {
		t.chain(i)
	}

	if r.request.cmd == cmdQueryDirectory {
		t.listing(i)
	}
}

// outline leaves of t what is there and each reply's status.
func (t transcript) outline() {
	for i := range t {
		if t[i].lines = nil; strings.HasSuffix(t[i].path, "/smb2.credits.granted") {
			t[i].is = ""
		}
	}
}

// part writes m, what of the step called step. A nil m is absent.
func (t *transcriber) part(step, what string, m *message) {
	p := part{path: step + "/" + what, step: step, is: absent}
	if n := t.count(p.path); n > 0 {
		p.path += "#" + strconv.Itoa(n+1)
	}

	if m != nil {
		p.lines, p.header = t.writer.write(p.path, m)

		switch what {
		case "request":
			p.is = sent
		case "break":
			p.is = present
		default:
			p.is = m.is
		}
	}

	t.parts = append(t.parts, p)
}

// count is how many parts there are at path so far.
func (t *transcriber) count(path string) (n int) {
	for _, p := range t.parts {
		if p.path == path || strings.HasPrefix(p.path, path+"#") {
			n++
		}
	}

	return n
}

// credits writes the credits ms granted, together, as those of path. With one of ms missing there
// is nothing to compare, and what misses is a difference already.
func (t *transcriber) credits(path, step string, ms ...*message) {
	p := part{path: path + "/smb2.credits.granted", step: step}
	if !slices.Contains(ms, nil) {
		var sum uint64
		for _, m := range ms {
			sum += m.granted
		}

		p.is = strconv.FormatUint(sum, 10)
	}

	t.parts = append(t.parts, p)
}

// asyncID writes the async ID of m, the final response to a request after its interim one, as
// that of path. With no m there is nothing to compare.
func (t *transcriber) asyncID(path, step string, m *message) {
	p := part{path: path + "/smb2.aid", step: step}

	switch {
	case m == nil:
	case m.aid == nil:
		p.is = absent
	default:
		p.is = t.writer.tokens.text(anAsyncID, m.aid, p.path, m)
	}

	t.parts = append(t.parts, p)
}

// chain writes the credits granted by the responses to the chain that begins with the i'th step,
// which may be that step alone. Those of a step that waits are compared one by one.
func (t *transcriber) chain(i int) {
	var ms []*message

	for _, r := range t.runs {
		if r.head == i && r.request != nil && !r.waits {
			ms = append(ms, r.reply, &message{granted: r.put})
		}
	}

	if len(ms) > 0 {
		t.credits(t.runs[i].name+"/reply", t.runs[i].name, ms...)
	}
}

// listing keeps the entries of the i'th step's page, and writes those of the whole listing after
// its last one: each entry by its name, then how many each page held.
func (t *transcriber) listing(i int) {
	r := t.runs[i]
	r.entries = t.writer.entries

	first := cmp.Or(r.lists, r.name)
	p := part{path: first + "/entries", step: first, is: present}

	var (
		entries []*node
		counts  []string
	)

	for j, o := range t.runs {
		if cmp.Or(o.lists, o.name) != first {
			continue
		}

		if j > i {
			return
		}

		p.pages = append(p.pages, o.name)
		entries = append(entries, o.entries...)
		counts = append(counts, strconv.Itoa(len(o.entries)))
	}

	slices.SortStableFunc(entries, func(a, b *node) int {
		return strings.Compare(a.child("smb2.filename").Show, b.child("smb2.filename").Show)
	})

	w := &t.writer
	w.start(&message{body: &node{}, conn: r.conn, reply: true})

	for _, e := range entries {
		at := w.add(line{path: p.path + "/" + e.child("smb2.filename").Show, text: present})

		for _, n := range e.Nodes {
			if n.Name != "smb2.next_offset" { // where the next entry of the page begins
				w.walk(at, e.Name, []*node{n})
			}
		}
	}

	w.add(line{path: p.path, text: strings.Join(counts, " "), sum: true})
	p.lines = w.lines
	t.parts = append(t.parts, p)
}

// answerAtOnce gives m, the final response to a request after an interim one, the form it has
// with no interim: that of a synchronous response, which holds the request's tree and no async ID.
func (m *message) answerAtOnce(request *message) {
	tree := request.body.find("smb2.tid")
	if tree == nil {
		return // a CANCEL has an async ID there itself, and gets no response
	}

	header := m.body.Nodes[0]
	for i, n := range header.Nodes {
		if n.Name == "smb2.aid" {
			header.Nodes = slices.Replace(header.Nodes, i, i+1,
				&node{Name: "smb2.header_reserved", Size: "4", Show: "0x00000000", Value: "00000000"},
				tree)

			break
		}
	}

	m.body.find("smb2.flags.async").Show = "False"
}

// A difference is a value of a script that is not the same on both sides.
type difference struct {
	path, reference, dittofs string
}

// compare is what differs between two runs of one script, in the order of its steps.
func compare(reference, dittofs transcript) []difference {
	var ds []difference

	skipped, differs := map[string]bool{}, map[string]bool{} // by step

	for _, pair := range pairs(reference, dittofs) {
		a, b := pair[0], pair[1]
		p := cmp.Or(a, b)

		if a == nil {
			a = &part{is: absent}
		}

		if b == nil {
			b = &part{is: absent}
		}

		switch {
		case a.is == unsent || b.is == unsent:
			if a.is != b.is {
				ds = append(ds, difference{p.path, a.is, b.is})
			}

			skipped[p.step] = true
		case skipped[p.step], a.is == "", b.is == "":
		case slices.ContainsFunc(p.pages, func(s string) bool { return differs[s] || skipped[s] }):
		case a.is == b.is:
			ds = append(ds, compareLines(a.lines, b.lines)...)
		case len(a.lines) == 0 || len(b.lines) == 0:
			ds = append(ds, difference{p.path, a.is, b.is})
			differs[p.step] = true
		default:
			// decision: where the statuses differ, the status is the one difference reported for
			// the body, since the two bodies are different structures. The header, which holds the
			// status, is compared all the same, and so are the credits, a part of their own.
			// Withdraw it if two statuses are found that share one body.
			ds = append(ds, compareLines(a.lines[:a.header], b.lines[:b.header])...)
			differs[p.step] = true
		}
	}

	return ds
}

// compareLines is what differs between two lists of lines.
func compareLines(as, bs []line) []difference {
	var ds []difference

	for _, pair := range pairs(as, bs) {
		a, b := pair[0], pair[1]
		d := difference{path: cmp.Or(a, b).path, reference: absent, dittofs: absent}

		if a != nil {
			d.reference = a.text
		}

		if b != nil {
			d.dittofs = b.text
		}

		switch {
		case within(d.path, ds):
			continue
		case a == nil || b == nil:
			if cmp.Or(a, b).order != nil {
				continue // each group of the list is a difference of its own
			}
		case a.order != nil:
			// The groups both have, in their order: one that only one side has differs by itself.
			d.reference = strings.Join(both(a.order, b.order), ", ")
			d.dittofs = strings.Join(both(b.order, a.order), ", ")

			if d.reference == d.dittofs {
				continue
			}
		case a.sum && len(ds) > 0, a.bits != "" && a.bits == b.bits, a.bits == b.bits && a.text == b.text:
			continue
		}

		ds = append(ds, d)
	}

	return ds
}

// within reports whether path is in a group that ds says is missing on one side.
func within(path string, ds []difference) bool {
	return slices.ContainsFunc(ds, func(d difference) bool {
		return (d.reference == absent || d.dittofs == absent) && strings.HasPrefix(path, d.path+"/")
	})
}

// both is the elements of as that bs has too.
func both(as, bs []string) (common []string) {
	for _, a := range as {
		if slices.Contains(bs, a) {
			common = append(common, a)
		}
	}

	return common
}

// pairs matches the elements of as and bs that are at one path: in the order of as, then those
// only bs has. The one a side lacks is nil.
func pairs[E interface{ at() string }](as, bs []E) [][2]*E {
	places := map[string]int{}
	for i := range bs {
		places[bs[i].at()] = i
	}

	ps := make([][2]*E, 0, len(as))
	taken := map[int]bool{}

	for i := range as {
		p := [2]*E{&as[i], nil}
		if j, ok := places[as[i].at()]; ok {
			p[1], taken[j] = &bs[j], true
		}

		ps = append(ps, p)
	}

	for j := range bs {
		if !taken[j] {
			ps = append(ps, [2]*E{nil, &bs[j]})
		}
	}

	return ps
}

// put gives the field called name under n another value. A bit keeps the place tshark draws it at.
func put(t *testing.T, n *node, name, show, value string) {
	t.Helper()

	f := field(t, n, name)
	f.Show, f.Value = show, value

	if f.Unmasked == "" {
		f.ShowName = ""
	}
}

// drop takes the nodes refuse picks out from under n, wherever they are.
func drop(n *node, refuse func(*node) bool) {
	n.Nodes = slices.DeleteFunc(n.Nodes, refuse)
	for _, k := range n.Nodes {
		drop(k, refuse)
	}
}

// What a script expects of the reference has to come from it. Catches a break or an interim response
// that a script has wrong, which two servers of one kind both leave out.
func TestAstray(t *testing.T) {
	without := func(number string) func(t *testing.T, ps []*node) []*node {
		return func(t *testing.T, ps []*node) []*node {
			return slices.Delete(ps, frame(t, ps, number), frame(t, ps, number)+1)
		}
	}

	for name, c := range map[string]struct {
		change func(t *testing.T, ps []*node) []*node
		want   map[string][]string
	}{
		"nothing":             {func(_ *testing.T, ps []*node) []*node { return ps }, map[string][]string{}},
		"no break":            {without("84"), map[string][]string{"open-b": {"the reference sent no break"}}},
		"no interim response": {without("89"), map[string][]string{"open-b": {"the reference sent no interim"}}},
		"a break too many": {func(t *testing.T, ps []*node) []*node {
			return slices.Insert(ps, frame(t, ps, "84"), ps[frame(t, ps, "84")])
		}, map[string][]string{"unexpected": {"the reference sent a break that no step expects"}}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := transcribed(t, c.change(t, piece(t, "lease")), scripts["lease"]).astray(); !maps.EqualFunc(got, c.want, slices.Equal) {
				t.Errorf("astray: %v, want %v", got, c.want)
			}
		})
	}
}

// A break that asks for no acknowledgement holds nothing back, so a server may send it on either
// side of the response. Catches the two orders taken for a difference, and a second response to
// such a request taken for its first.
func TestABreakThatHoldsNothingBack(t *testing.T) {
	steps := slices.Clone(scripts["lease"])
	steps[1].trails = true

	late := piece(t, "lease")
	i := frame(t, late, "84")
	late = append(slices.Delete(late, i, i+1), piece(t, "lease")[i])

	once := transcribed(t, piece(t, "lease"), steps)
	if ds := compare(once, transcribed(t, late, steps)); len(ds) > 0 {
		t.Errorf("they differ: %+v", ds)
	}

	twice := piece(t, "lease")
	i = frame(t, twice, "92")
	twice = slices.Insert(twice, i, twice[i])

	want := []difference{{"unexpected/reply", absent, success}}
	if ds := compare(once, transcribed(t, twice, steps)); !slices.Equal(ds, want) {
		t.Errorf("with a second response they differ by %+v, want %+v", ds, want)
	}
}

// One thing changed in a run is one difference, at its path. Catches a comparison that sees
// which fields are there and not their values, one that stops at the security blob, or at the
// bits it knows a name for, and one cause reported many times over.
func TestOneChange(t *testing.T) {
	for name, c := range map[string]struct {
		piece  string
		change func(t *testing.T, ps []*node) []*node
		want   []difference
	}{
		"a lease state": {"lease", func(t *testing.T, ps []*node) []*node {
			put(t, ps[frame(t, ps, "82")], "smb2.lease.lease_state", "0x00000003", "03000000")
			put(t, ps[frame(t, ps, "82")], "smb2.lease.lease_state.write_caching", "False", "0")
			return ps
		}, []difference{{"open-a/reply/RqLs/smb2.lease.lease_state.write_caching", "True", "False"}}},
		"a status": {"lease", func(t *testing.T, ps []*node) []*node {
			field(t, ps[frame(t, ps, "86")], "smb2.nt_status").ShowName = "NT Status: " + denied
			field(t, ps[frame(t, ps, "86")], "smb2.nt_status").Show = "0xc0000022"
			drop(ps[frame(t, ps, "86")], func(n *node) bool { return strings.HasPrefix(n.Name, "smb2.create.") })
			return ps
		}, []difference{{"open-c/reply/smb2.nt_status", success, denied}}},
		"the header beside a status": {"lease", func(t *testing.T, ps []*node) []*node {
			field(t, ps[frame(t, ps, "86")], "smb2.nt_status").ShowName = "NT Status: " + denied
			field(t, ps[frame(t, ps, "86")], "smb2.nt_status").Show = "0xc0000022"
			field(t, ps[frame(t, ps, "86")], "smb2.flags.signature").Show = "False"
			put(t, ps[frame(t, ps, "86")], "smb2.tid", "0x00000007", "07000000")
			return ps
		}, []difference{
			{"open-c/reply/smb2.nt_status", success, denied},
			{"open-c/reply/smb2.flags.signature", "True", "False"},
			{"open-c/reply/smb2.tid", "0xac29321f", "<tree of reply/smb2.tid>"},
		}},
		"a credit": {"lease", func(t *testing.T, ps []*node) []*node {
			put(t, ps[frame(t, ps, "86")], "smb2.credits.granted", "1", "0100")
			return ps
		}, []difference{{"open-c/reply/smb2.credits.granted", "2", "1"}}},
		"the credits of a step that waits": {"lease", func(t *testing.T, ps []*node) []*node {
			put(t, ps[frame(t, ps, "89")], "smb2.credits.granted", "0", "0000")
			put(t, ps[frame(t, ps, "92")], "smb2.credits.granted", "1", "0100")
			return ps
		}, []difference{
			{"open-b/interim/smb2.credits.granted", "1", "0"},
			{"open-b/reply/smb2.credits.granted", "0", "1"},
		}},
		"an NTLM challenge's flag": {"session", func(t *testing.T, ps []*node) []*node {
			put(t, ps[frame(t, ps, "4")], "ntlmssp.negotiatesign", "False", "0")
			return ps
		}, []difference{{"sign-in/reply/ntlmssp.negotiatesign", "True", "False"}}},
		"a capability with no name": {"session", func(t *testing.T, ps []*node) []*node {
			put(t, ps[frame(t, ps, "74")], "smb2.capabilities", "0x0000010f", "0f010000")
			return ps
		}, []difference{{"negotiate/reply/smb2.capabilities", "0x0000000f", "0x0000010f"}}},
		"a missing context": {"contexts", func(t *testing.T, ps []*node) []*node {
			drop(ps[frame(t, ps, "80")], func(n *node) bool { return n.child("smb2.tag") != nil && n.child("smb2.tag").Show == "RqLs" })
			return ps
		}, []difference{{"create/reply/RqLs", present, absent}}},
		"contexts in another order": {"contexts", func(t *testing.T, ps []*node) []*node {
			in := field(t, ps[frame(t, ps, "80")], "smb2.create.extrainfo")
			slices.Reverse(in.Nodes)
			return ps
		}, []difference{{"create/reply/smb2.tag", "DHnQ, RqLs", "RqLs, DHnQ"}}},
		"a missing entry": {"listing", func(t *testing.T, ps []*node) []*node {
			drop(ps[frame(t, ps, "60")], func(n *node) bool {
				return n.child("smb2.filename") != nil && n.child("smb2.filename").Show == "smb2_open"
			})
			return ps
		}, []difference{{"list/entries/smb2_open", present, absent}}},
		"an entry's size": {"listing", func(t *testing.T, ps []*node) []*node {
			put(t, ps[frame(t, ps, "60")], "smb2.eof", "7", "0700000000000000")
			return ps
		}, []difference{{"list/entries/./smb2.eof", "0", "7"}}},
		"the end of a listing": {"listing", func(t *testing.T, ps []*node) []*node {
			field(t, ps[frame(t, ps, "60")], "smb2.nt_status").ShowName = "NT Status: " + denied
			field(t, ps[frame(t, ps, "60")], "smb2.nt_status").Show = "0xc0000022"
			drop(ps[frame(t, ps, "60")], func(n *node) bool { return n.Name == "smb2.find.info_blob" })
			return ps
		}, []difference{{"list/reply/smb2.nt_status", success, denied}}},
		"the length of what is no listing": {"volume", func(t *testing.T, ps []*node) []*node {
			put(t, ps[frame(t, ps, "206")], "smb2.olb.length", "36", "24000000")
			return ps
		}, []difference{{"volume/reply/smb2.olb.length", "34", "36"}}},
		"a break too many": {"lease", func(t *testing.T, ps []*node) []*node {
			return slices.Insert(ps, frame(t, ps, "84"), ps[frame(t, ps, "84")])
		}, []difference{{"unexpected/break", absent, present}}},
		"a break after the open it holds back": {"lease", func(t *testing.T, ps []*node) []*node {
			late := ps[frame(t, ps, "84")]
			return append(slices.Delete(ps, frame(t, ps, "84"), frame(t, ps, "84")+1), late)
		}, []difference{{"open-b/break", present, absent}, {"unexpected/break", absent, present}}},
		"a break before the open that causes it": {"lease", func(t *testing.T, ps []*node) []*node {
			i := frame(t, ps, "83")
			ps[i], ps[i+1] = ps[i+1], ps[i]
			return ps
		}, []difference{{"open-b/break", present, absent}, {"unexpected/break", absent, present}}},
		"no break": {"lease", func(t *testing.T, ps []*node) []*node {
			return slices.Delete(ps, frame(t, ps, "84"), frame(t, ps, "84")+1)
		}, []difference{{"open-b/break", present, absent}}},
		"no interim response where one is due": {"lease", func(t *testing.T, ps []*node) []*node {
			return slices.Delete(ps, frame(t, ps, "89"), frame(t, ps, "89")+1)
		}, []difference{{"open-b/interim", "STATUS_PENDING (0x00000103)", absent}}},
		"another async ID in the end": {"lease", func(t *testing.T, ps []*node) []*node {
			put(t, ps[frame(t, ps, "92")], "smb2.aid", "0x00000000000000ff", "ff00000000000000")
			return ps
		}, []difference{{"open-b/reply/smb2.aid", "<async ID of interim/smb2.aid>", "<async ID of reply/smb2.aid>"}}},
		"a reply to a CANCEL": {"cancel", func(t *testing.T, ps []*node) []*node {
			reply := piece(t, "cancel")[frame(t, ps, "301")]
			field(t, reply, "smb2.cmd").Show = "12"
			return slices.Insert(ps, frame(t, ps, "301"), reply)
		}, []difference{{"cancel/reply", absent, "STATUS_CANCELLED (0xc0000120)"}}},
		"the file of another open": {"open", func(t *testing.T, ps []*node) []*node {
			a := field(t, ps[frame(t, ps, "16")], "smb2.fid")
			put(t, ps[frame(t, ps, "25")], "smb2.fid", a.Show, a.Value)
			return ps
		}, []difference{{"read/request/smb2.fid", "<file of create-b/reply/smb2.fid>", "<file of create-a/reply/smb2.fid>"}}},
		"no time in place of one": {"open", func(t *testing.T, ps []*node) []*node {
			put(t, ps[frame(t, ps, "16")], "smb2.create.time", "1970-01-01T00:00:00.000000000Z", "0000000000000000")
			return ps
		}, []difference{{"create-a/reply/smb2.create.time", "<time>", "zero"}}},
		"the statuses of two like requests": {"creates", func(t *testing.T, ps []*node) []*node {
			a, b := field(t, ps[frame(t, ps, "52")], "smb2.nt_status"), field(t, ps[frame(t, ps, "66")], "smb2.nt_status")
			*a, *b = *b, *a
			return ps
		}, []difference{
			{"missing/reply/smb2.nt_status", "STATUS_OBJECT_NAME_NOT_FOUND (0xc0000034)", success},
			{"made/reply/smb2.nt_status", success, "STATUS_OBJECT_NAME_NOT_FOUND (0xc0000034)"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			reference := transcribed(t, piece(t, c.piece), scripts[c.piece])
			if ds := compare(reference, transcribed(t, piece(t, c.piece), scripts[c.piece])); len(ds) > 0 {
				t.Fatalf("the capture differs from itself: %+v", ds)
			}

			got := compare(reference, transcribed(t, c.change(t, piece(t, c.piece)), scripts[c.piece]))
			if !slices.Equal(got, c.want) {
				t.Errorf("differs in %+v\nwant %+v", got, c.want)
			}
		})
	}
}

// A connection the server closed in place of a reply is an outcome of the step. Catches one read
// as a reply not captured, or as none expected.
func TestAClosedConnection(t *testing.T) {
	create := []step{{name: "create", id: 7}}
	reference := transcribed(t, piece(t, "open")[:2], create)

	want := []difference{{"create/reply", "STATUS_SUCCESS (0x00000000)", closed}}
	if got := compare(reference, transcribed(t, piece(t, "closed"), create)); !slices.Equal(got, want) {
		t.Errorf("differs in %+v, want %+v", got, want)
	}

	byClient := piece(t, "closed")
	put(t, byClient[1], "tcp.srcport", field(t, byClient[0], "tcp.srcport").Show, "")

	want[0].dittofs = absent
	if got := compare(reference, transcribed(t, byClient, create)); !slices.Equal(got, want) {
		t.Errorf("closed by the client: differs in %+v, want %+v", got, want)
	}
}

// What tshark works out itself, such as the frame a request's reply is in and the time it took, is
// no part of a message. Catches it compared, which no two runs would pass, the frames it gives the
// size of a file's handle included.
func TestWhatTsharkAdds(t *testing.T) {
	other := piece(t, "open")

	added, frames := 0, 0

	var change func(ns []*node)

	change = func(ns []*node) {
		for _, n := range ns {
			switch {
			case n.Size == "0" && len(n.Nodes) == 0:
				n.Show, added = "another", added+1
			case strings.HasSuffix(n.Name, "_frame"):
				n.Show, frames = "1000", frames+1
			}

			change(n.Nodes)
		}
	}

	for _, p := range other {
		change(p.child("smb2").Nodes)
	}

	if added == 0 || frames == 0 {
		t.Fatalf("the piece holds %d fields tshark added with no size and %d frames with one", added, frames)
	}

	reference := transcribed(t, piece(t, "open"), scripts["open"])
	if ds := compare(reference, transcribed(t, other, scripts["open"])); len(ds) > 0 {
		t.Errorf("they differ: %+v", ds)
	}
}

// What two correct servers do each in its own way is no difference: whether an interim response
// came first where the script expects none, which reply of a chain grants its credits, and where a
// buffer that is empty would be. Catches noise taken for a bug, and the place of a buffer that is
// not empty passed over with it.
func TestFormsOfTheSameAnswer(t *testing.T) {
	t.Run("an empty buffer's place", func(t *testing.T) {
		const noContexts, information = "16", "24" // the frames of a reply with an empty buffer, and of one with a full

		for in, want := range map[string]int{noContexts: 0, information: 1} {
			other := piece(t, "open")
			put(t, other[frame(t, other, in)], "smb2.olb.offset", "0x00000098", "9800")

			reference := transcribed(t, piece(t, "open"), scripts["open"])
			if ds := compare(reference, transcribed(t, other, scripts["open"])); len(ds) != want {
				t.Errorf("in frame %s they differ: %+v, want %d differences", in, ds, want)
			}
		}
	})
	t.Run("an interim response", func(t *testing.T) {
		steps := slices.Clone(scripts["lease"])
		steps[1].waits = false

		atOnce := piece(t, "lease")
		atOnce = slices.Delete(atOnce, frame(t, atOnce, "89"), frame(t, atOnce, "89")+1)
		final := atOnce[frame(t, atOnce, "92")]
		put(t, final, "smb2.credits.granted", "1", "0100")
		put(t, final, "smb2.flags", "0x00000019", "19000000")
		put(t, final, "smb2.flags.async", "False", "0")

		header := final.child("smb2").Nodes[0]
		for i, n := range header.Nodes {
			if n.Name == "smb2.aid" {
				sync := piece(t, "lease")[frame(t, piece(t, "lease"), "86")]
				header.Nodes = slices.Replace(header.Nodes, i, i+1, field(t, sync, "smb2.header_reserved"), field(t, sync, "smb2.tid"))

				break
			}
		}

		if ds := compare(transcribed(t, piece(t, "lease"), steps), transcribed(t, atOnce, steps)); len(ds) > 0 {
			t.Errorf("they differ: %+v", ds)
		}
	})
	t.Run("a chain's credits", func(t *testing.T) {
		first := piece(t, "chain")
		replies := first[frame(t, first, "391")].Nodes
		last := replies[len(replies)-1]
		put(t, first[frame(t, first, "391")], "smb2.credits.granted", "2", "0200")
		put(t, last, "smb2.credits.granted", "0", "0000")

		reference := transcribed(t, piece(t, "chain"), scripts["chain"])
		if ds := compare(reference, transcribed(t, first, scripts["chain"])); len(ds) > 0 {
			t.Errorf("they differ: %+v", ds)
		}
	})
}

// paged is a listing in two pages and its end, made of the one Samba gave in a page: its entries
// as arrange leaves them, the first cut of them on the first page, whose length is length. Two are
// names of one file.
func paged(t *testing.T, arrange func([]*node), cut int, length string) transcript {
	t.Helper()

	ps, again := piece(t, "listing"), piece(t, "listing")

	entries := field(t, ps[frame(t, ps, "60")], "smb2.find.info_blob")
	*field(t, entries.Nodes[4], "smb2.file_id") = *field(t, entries.Nodes[5], "smb2.file_id")

	rest := field(t, again[frame(t, again, "60")], "smb2.find.info_blob")

	put(t, ps[frame(t, ps, "60")], "smb2.olb.length", length, "")
	arrange(entries.Nodes)
	rest.Nodes = entries.Nodes[cut:]
	entries.Nodes = entries.Nodes[:cut]

	for _, page := range [][]*node{entries.Nodes, rest.Nodes} {
		for i, e := range page {
			next := "144"
			if i == len(page)-1 {
				next = "0"
			}

			put(t, e, "smb2.next_offset", next, "")
		}
	}

	for _, p := range again[:2] {
		put(t, p, "smb2.msg_id", "100", "")
	}

	ps = append(ps, again[:2]...)

	return transcribed(t, ps, []step{
		{name: "list", id: 29}, {name: "next", id: 100, lists: "list"}, {name: "end", id: 157, lists: "list"},
	})
}

// A listing is compared by its entries, over all its pages, by how many each page holds and by the
// pages' lengths. Catches the server's own order taken for a bug, also by the length it gives a
// page, whose last entry has no padding, and a page cut short or padded too far that passes.
func TestListings(t *testing.T) {
	asSent := func([]*node) {}
	reference := paged(t, asSent, 4, "562")

	if ds := compare(reference, paged(t, slices.Reverse[[]*node], 4, "566")); len(ds) > 0 {
		t.Errorf("another order differs: %+v", ds)
	}

	want := []difference{{"list/entries", "4 3 0", "3 4 0"}}
	if ds := compare(reference, paged(t, asSent, 3, "562")); !slices.Equal(ds, want) {
		t.Errorf("a page cut short differs in %+v, want %+v", ds, want)
	}

	want = []difference{{"list/reply/smb2.olb.length", "568", "576"}}
	if ds := compare(reference, paged(t, asSent, 4, "570")); !slices.Equal(ds, want) {
		t.Errorf("a longer page differs in %+v, want %+v", ds, want)
	}
}

// The opening of a script is compared by its statuses alone. Catches one compared whole, whose
// differences every script would repeat, and one not compared at all.
func TestAnOpening(t *testing.T) {
	steps := slices.Clone(scripts["session"])
	steps[1].opening = true
	reference := transcribed(t, piece(t, "session"), steps)

	ps := piece(t, "session")
	reply := ps[frame(t, ps, "74")]
	put(t, reply, "smb2.credits.granted", "7", "0700")
	put(t, reply, "smb2.max_read_size", "4096", "00100000")

	if got := compare(reference, transcribed(t, ps, steps)); len(got) != 0 {
		t.Errorf("another size and other credits: %v, want no difference", got)
	}

	status := field(t, reply, "smb2.nt_status")
	status.Show, status.ShowName = "0xc0000022", "NT Status: "+denied

	want := []difference{{"negotiate/reply", success, denied}}
	if got := compare(reference, transcribed(t, ps, steps)); !slices.Equal(got, want) {
		t.Errorf("another status: %v, want %v", got, want)
	}
}

// A step that was not sent, for want of what an earlier one did not get, is no failure of its own:
// the earlier step's is. Catches one cause red at every step after it, and a script that ends
// early unseen: after nothing at all, after another flag or credit count or a reply the reference
// has not, which stop no script, or after a status the list excuses. What else differs after that
// step is told all the same, and a step that neither side sent is no difference.
func TestAStepNotSent(t *testing.T) {
	const without = 4 // steps of the script

	steps := slices.Clone(scripts["open"])
	for i := without; i < len(steps); i++ {
		steps[i].unsent = true
	}

	var (
		asSent = func(ps []*node) []*node { return ps }
		refuse = func(ps []*node) []*node {
			status := field(t, ps[len(ps)-1], "smb2.nt_status")
			status.Show, status.ShowName = "0xc0000022", "NT Status: "+denied

			return ps
		}
		grant = func(ps []*node) []*node {
			put(t, ps[1], "smb2.credits.granted", "9", "0900")
			return ps
		}

		info    = difference{"info/request", sent, unsent}
		read    = difference{"read/request", sent, unsent}
		last    = difference{"close-b/request", sent, unsent}
		refused = difference{"create-b/reply/smb2.nt_status", success, denied}
		silent  = difference{"create-b/reply", success, absent}
		credits = difference{"create-a/reply/smb2.credits.granted", "1", "9"}
		flag    = difference{"create-a/reply/smb2.flags.signature", "True", "False"}
	)

	cut := transcribed(t, piece(t, "open")[:2*without], steps)
	if ds := compare(cut, cut); len(ds) > 0 {
		t.Errorf("not sent on either side: differs in %+v", ds)
	}

	reference := transcribed(t, piece(t, "open"), scripts["open"])

	for name, c := range map[string]struct {
		change       func([]*node) []*node
		excused, red []difference
	}{
		"nothing explains it":     {asSent, nil, []difference{info}},
		"an open refused does":    {refuse, nil, []difference{refused}},
		"an open not answered":    {func(ps []*node) []*node { return ps[:len(ps)-1] }, nil, []difference{silent}},
		"other credits do not":    {grant, nil, []difference{credits, info}},
		"nor do excused ones":     {grant, []difference{credits}, []difference{info}},
		"nor an excused refusal":  {refuse, []difference{refused}, []difference{info}},
		"one excused, not others": {refuse, []difference{refused, info}, []difference{read}},
		"every one excused":       {refuse, []difference{refused, info, read, last}, nil},
		"what else differs is red": {func(ps []*node) []*node {
			put(t, ps[len(ps)-1], "smb2.credits.granted", "9", "0900")
			return refuse(ps)
		}, nil, []difference{refused, {"create-b/reply/smb2.credits.granted", "1", "9"}}},
		"another flag does not": {func(ps []*node) []*node {
			field(t, ps[1], "smb2.flags.signature").Show = "False"
			return ps
		}, nil, []difference{flag, info}},
	} {
		var es []entry
		for _, d := range c.excused {
			step, field, _ := strings.Cut(d.path, "/")
			es = append(es, entry{Script: "open", Steps: []string{step}, Field: field, Reference: d.reference, DittoFS: d.dittofs})
		}

		packets := c.change(piece(t, "open")[:2*without])

		red, stale := check("open", compare(reference, transcribed(t, packets, steps)), es)
		if !slices.Equal(red, c.red) || len(stale) > 0 {
			t.Errorf("%s: red %+v and out of date %+v, want %+v alone", name, red, stale, c.red)
		}
	}

	for name, c := range map[string]struct{ ds, red []difference }{
		"a reply where the reference has none": {
			[]difference{{"create-b/reply", absent, success}, info},
			[]difference{{"create-b/reply", absent, success}, info},
		},
		"a connection closed where the reference has no reply": {
			[]difference{{"create-b/reply", absent, closed}, info},
			[]difference{{"create-b/reply", absent, closed}},
		},
		"a listed file called reply": {
			[]difference{{"list/entries/reply", present, absent}, info},
			[]difference{{"list/entries/reply", present, absent}, info},
		},
		"a step the reference did not send": {
			[]difference{{"info/request", unsent, sent}, {"read/request", unsent, sent}},
			[]difference{{"info/request", unsent, sent}},
		},
	} {
		if red, _ := check("open", c.ds, nil); !slices.Equal(red, c.red) {
			t.Errorf("%s: red %+v, want %+v", name, red, c.red)
		}
	}
}
