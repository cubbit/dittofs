package wire

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// A kind is a sort of value that means nothing to an SMB client, so a token stands for it
// (RFC 20 §8.3). The token of an ID names the first place that held the value, which shows
// whether a later message holds the same one. A value of zeros or of ones, and one the script was
// first to send, is compared as it is.
type kind struct {
	name string
	// one is set where every value is one token, as whether two are equal says nothing.
	one bool
	// always is set where the script's own value is a token too.
	always bool
	// only is what a value starts with, for a field that also holds values compared as they are.
	only string
	// within is what the value is unique in, where that is not the server.
	within func(*message) string
}

var (
	aSession  = kind{name: "session"}
	aTree     = kind{name: "tree", within: func(m *message) string { return m.body.show("smb2.sesid") }}
	anAsyncID = kind{name: "async ID", within: func(m *message) string { return strconv.Itoa(m.conn) }}
	aFile     = kind{name: "file"}
	aNumber   = kind{name: "file number"}
	aGUID     = kind{name: "GUID"}
	aName     = kind{name: "name"}
	aSID      = kind{name: "SID", only: "S-1-5-21-"}
	aVolume   = kind{name: "volume"}
	aKey      = kind{name: "resume key"}

	// ponytail: a server's time is one token, since Samba stamps files with a clock whose step
	// is some milliseconds, so two operations may or may not get the same one. This can't see a
	// time that changed by mistake. Number the times of a file by field if a script needs that.
	aClock     = kind{name: "time", one: true}
	aSpace     = kind{name: "space", one: true}
	aNonce     = kind{name: "nonce", one: true, always: true}
	aSignature = kind{name: "signature", one: true, always: true}
)

// kinds are the fields that hold one, by tshark's name, after the field they are in where that
// name has two meanings.
var kinds = map[string]kind{
	"smb2.sesid":          aSession,
	"smb2.previous_sesid": aSession,
	"smb2.tid":            aTree,
	"smb2.aid":            anAsyncID,
	"smb2.fid":            aFile,

	"smb2.file_id":     aNumber,
	"smb2.qfid_fid":    aNumber,
	"smb.index_number": aNumber,

	"smb2.server_guid":     aGUID,
	"smb2.object_id":       aGUID,
	"smb2.birth_volume_id": aGUID,
	"smb2.birth_object_id": aGUID,
	"smb2.domain_id":       aGUID,

	"smb2.fsctl.cchunk.resume_key": aKey,

	"nt.sid":            aSID,
	"smb.volume.serial": aVolume,

	"smb2.fs_size_info/smb.alloc_size64":      aSpace,
	"smb2.fs_full_size_info/smb.alloc_size64": aSpace,
	"smb.free_alloc_units":                    aSpace,
	"smb.caller_free_alloc_units":             aSpace,
	"smb.actual_free_alloc_units":             aSpace,

	"ntlmssp.challenge.target_name":                   aName,
	"ntlmssp.challenge.target_info.nb_domain_name":    aName,
	"ntlmssp.challenge.target_info.nb_computer_name":  aName,
	"ntlmssp.challenge.target_info.dns_domain_name":   aName,
	"ntlmssp.challenge.target_info.dns_computer_name": aName,

	"smb2.create.time":                        aClock,
	"smb2.last_access.time":                   aClock,
	"smb2.last_write.time":                    aClock,
	"smb2.last_change.time":                   aClock,
	"smb2.current_time":                       aClock,
	"smb2.boot_time":                          aClock,
	"smb.create.time":                         aClock,
	"smb.access.time":                         aClock,
	"smb.last_write.time":                     aClock,
	"smb.change.time":                         aClock,
	"ntlmssp.challenge.target_info.timestamp": aClock,

	"smb2.negotiate_context.salt": aNonce,
	"ntlmssp.ntlmserverchallenge": aNonce,
	"ntlmssp.ntlmclientchallenge": aNonce,
	"ntlmssp.auth.lmresponse":     aNonce,
	"ntlmssp.auth.ntresponse":     aNonce,
	"ntlmssp.auth.sesskey":        aNonce,
	"ntlmssp.authenticate.mic":    aNonce,
	"ntlmssp.verf.body":           aNonce,
	"spnego.mechListMIC":          aSignature,
	"smb2.signature":              aSignature,
}

// leftOut are the fields not compared where they stand.
var leftOut = map[string]bool{
	// What a reply is matched to its request by.
	"smb2.msg_id": true,
	// Compared apart, as a sum.
	"smb2.credits.granted": true,
	// tshark's own, though they have a size.
	"smb2.preauth_hash":     true,
	"dcerpc.nt.open_frame":  true,
	"dcerpc.nt.close_frame": true,
	"_ws.expert":            true,
	// The lengths of names, and places after one.
	"ntlmssp.challenge.target_info.length":      true,
	"ntlmssp.challenge.target_info.maxlen":      true,
	"ntlmssp.challenge.target_info.offset":      true,
	"ntlmssp.challenge.target_info.item.length": true,
}

// named are the fields that name the group they are in, by which it is matched: a create context,
// a negotiate context, a pair of the NTLM challenge.
var named = map[string]bool{
	"smb2.tag":                                true,
	"smb2.negotiate_context.type":             true,
	"ntlmssp.challenge.target_info.item.type": true,
}

// tokens gives each value of a run its text, a token or the value itself.
type tokens map[string]string

// text is what is compared of n, a field of kind k in m.
func (t tokens) text(k kind, n *node, path string, m *message) string {
	switch {
	case n.Value == "" || !strings.HasPrefix(n.Show, k.only):
		return n.Show
	case strings.Trim(n.Value, "0") == "":
		return "zero"
	case strings.Trim(n.Value, "f") == "":
		return "all ones"
	case k.always:
		return "<" + k.name + ">"
	}

	id := k.name + " " + n.Value
	if k.within != nil {
		id += " in " + k.within(m)
	}

	if _, ok := t[id]; !ok {
		switch {
		case !m.reply:
			t[id] = n.Show
		case k.one:
			t[id] = "<" + k.name + ">"
		default:
			t[id] = fmt.Sprintf("<%s of %s>", k.name, path)
		}
	}

	// A place in the same step is told without its name, so a rule that shows in every step reads
	// the same in each.
	step, _, _ := strings.Cut(path, "/")

	return strings.Replace(t[id], " of "+step+"/", " of ", 1)
}

// text is a field's value as tshark shows it, after the name it gives the value, if any.
func text(n *node) string {
	if _, label, ok := strings.Cut(n.ShowName, ": "); ok && strings.HasSuffix(label, "("+n.Show+")") {
		return label
	}

	return n.Show
}

// A line is one value compared: its path, <step>/<message>/<field>, and its text.
type line struct {
	path, text string
	// bits are the ones of a field of flags that have no name, compared in place of the text,
	// as each of the others is a line of its own.
	bits string
	// order is the groups of a list that is matched by name, in the order they came.
	order []string
	// sum is set on a line that says nothing new once a line before it differs.
	sum bool
}

func (l line) at() string { return l.path }

// A writer turns messages into lines.
type writer struct {
	tokens  tokens
	m       *message
	lines   []line
	places  map[string]int // the place in lines of each path
	times   map[string]int // how often a path occurs
	entries []*node        // of a listing, met on the way
}

// write is the lines of m, whose path is path, and how many of them, the first ones, are its
// header's.
func (w *writer) write(path string, m *message) (lines []line, header int) {
	w.start(m)
	w.walk(path, "", m.body.Nodes[:1])
	header = len(w.lines)
	w.walk(path, "", m.body.Nodes[1:])

	return w.lines, header
}

// start empties w for what m holds.
func (w *writer) start(m *message) {
	*w = writer{tokens: w.tokens, m: m, places: map[string]int{}, times: map[string]int{}}
}

// add adds l, its path numbered from the second time it occurs, and answers that path.
func (w *writer) add(l line) string {
	w.times[l.path]++
	if n := w.times[l.path]; n > 1 {
		l.path = fmt.Sprintf("%s#%d", l.path, n)
	}

	w.places[l.path] = len(w.lines)
	w.lines = append(w.lines, l)

	return l.path
}

// opaque are the bytes of a sign-in token, which tshark also reads in the node after them.
var opaque = map[string]bool{"spnego.mechToken": true, "spnego.responseToken": true}

// walk adds the lines of nodes, all in the field called in.
func (w *writer) walk(path, in string, nodes []*node) {
	for i, n := range nodes {
		after := &node{}
		if i+1 < len(nodes) {
			after = nodes[i+1]
		}

		k, token := kinds[in+"/"+n.Name]
		if !token {
			k, token = kinds[n.Name]
		}

		at := path + "/" + n.Name

		switch {
		case n.Name == "" || n.XMLName.Local == "proto":
			w.group(path, in, n)
		case leftOut[n.Name], opaque[n.Name] && after.XMLName.Local == "proto":
		case n.Name == "smb2.olb.offset" && after.Name == "smb2.olb.length" && after.Show == "0":
			// Where a buffer that is empty would be.
		case n.Name == "smb2.olb.length" && after.Name == "smb2.security_blob":
			// The length of what holds a server's name.
		case n.Name == "smb2.olb.length" && w.m.reply && w.m.cmd == cmdQueryDirectory:
			w.add(line{path: at, text: padded(n.Show)})
		case n.Size == "0" && len(n.Nodes) == 0:
			// tshark worked it out: the server did not send it.
		case strings.HasPrefix(n.Name, "smb2.find.") && n.child("smb2.filename") != nil:
			w.entries = append(w.entries, n)
		case token:
			w.add(line{path: at, text: w.tokens.text(k, n, at, w.m)})
		default:
			if l, ok := own(n); ok {
				l.path = at
				w.add(l)
			}

			w.walk(path, n.Name, n.Nodes)
		}
	}
}

// padded is the length of a page of a listing with its last entry padded as the others are. That one
// is not, and which entry comes last is the server's to choose.
func padded(length string) string {
	const entryAlign = 8

	n, err := strconv.Atoi(length)
	if err != nil {
		return length
	}

	return strconv.Itoa(roundUp(n, entryAlign))
}

// group adds the lines of a node with no name of its own, under the name a field in it gives it.
func (w *writer) group(path, in string, n *node) {
	for _, k := range n.Nodes {
		if !named[k.Name] {
			continue
		}

		at := w.add(line{path: path + "/" + text(k), text: "present"})
		list := path + "/" + k.Name

		if _, ok := w.places[list]; !ok {
			w.add(line{path: list})
		}

		i := w.places[list]
		w.lines[i].order = append(w.lines[i].order, strings.TrimPrefix(at, path+"/"))
		w.walk(at, in, n.Nodes)

		return
	}

	w.walk(path, in, n.Nodes)
}

// own is the line of n's own value: none for a field that is only the bytes of those in it.
func own(n *node) (line, bool) {
	l := line{text: text(n)}
	if len(n.Nodes) == 0 {
		return l, true
	}

	if v, err := strconv.ParseUint(n.Show, 0, 64); err == nil {
		if mask := bitsNamed(n); mask != 0 {
			l.bits = fmt.Sprintf("%#x", v&^mask)
		}

		return l, true
	}

	return l, n.Show != "" && strings.ReplaceAll(n.Show, ":", "") != n.Value
}

// bitRE is how tshark draws the bits a field takes in the number it is part of, "..1." and so on.
var bitRE = regexp.MustCompile(`^([01.]| )+ = `)

// bitsNamed is the bits of n that a field under it stands for.
func bitsNamed(n *node) (mask uint64) {
	for _, k := range n.Nodes {
		if k.Unmasked != "" {
			var bits uint64

			for _, c := range bitRE.FindString(k.ShowName) {
				switch c {
				case '0', '1':
					bits = bits<<1 | 1
				case '.':
					bits <<= 1
				}
			}

			mask |= bits
		}

		mask |= bitsNamed(k)
	}

	return mask
}

// replace gives the field called name, wherever nodes hold it, the value another server would
// send: the same one in the same place. It answers how many it replaced.
func replace(nodes []*node, name string) (replaced int) {
	for _, n := range nodes {
		if n.Name == name && strings.Trim(n.Value, "0") != "" && strings.Trim(n.Value, "f") != "" {
			raw := strings.ReplaceAll(n.Show, ":", "") == n.Value
			first, _ := strconv.ParseUint(n.Value[:1], 16, 8)
			n.Value = strconv.FormatUint(first^1, 16) + n.Value[1:]

			n.Show, n.ShowName = "another server's "+n.Value, ""
			if raw {
				n.Show = n.Value
			}

			replaced++
		}

		replaced += replace(n.Nodes, name)
	}

	return replaced
}

// Two servers that differ only in what means nothing to a client compare equal. Catches a value
// with no rule, or a length that moves with a server's name, taken for a bug.
func TestServersOwnValuesAreTokens(t *testing.T) {
	times := []string{"smb2.create.time", "smb2.last_access.time", "smb2.last_write.time", "smb2.last_change.time"}

	for name, names := range map[string][]string{
		"session": {
			"smb2.sesid", "smb2.server_guid", "smb2.negotiate_context.salt", "smb2.current_time",
			"smb2.preauth_hash", "smb2.security_blob", "spnego.responseToken", "ntlmssp.ntlmserverchallenge",
			"ntlmssp.challenge.target_name", "ntlmssp.string.length", "ntlmssp.string.maxlen", "ntlmssp.string.offset",
			"ntlmssp.challenge.target_info.length", "ntlmssp.challenge.target_info.maxlen",
			"ntlmssp.challenge.target_info.offset", "ntlmssp.challenge.target_info.item.length",
			"ntlmssp.challenge.target_info.nb_domain_name", "ntlmssp.challenge.target_info.nb_computer_name",
			"ntlmssp.challenge.target_info.dns_computer_name", "ntlmssp.challenge.target_info.timestamp",
		},
		"lease":   append([]string{"smb2.fid", "smb2.aid", "smb2.signature"}, times...),
		"listing": append([]string{"smb2.file_id"}, times...),
		"volume":  {"smb.volume.serial", "smb.create.time", "smb.alloc_size64", "smb.free_alloc_units"},
	} {
		t.Run(name, func(t *testing.T) {
			other := piece(t, name)

			for _, n := range names {
				if replace(other, n) == 0 {
					t.Fatalf("the piece holds no %s", n)
				}
			}

			if name == "session" {
				for _, number := range []string{"4", "74"} { // the blob holds the names
					field(t, other[frame(t, other, number)], "smb2.olb.length").Show = "1000"
				}
			}

			reference := transcribed(t, piece(t, name), scripts[name])
			if ds := compare(reference, transcribed(t, other, scripts[name])); len(ds) > 0 {
				t.Errorf("they differ: %+v", ds)
			}
		})
	}
}

// tshark has other names for the space of a volume in its full size than in its size. Catches one of
// them with no rule, which two servers that share a disk can't show.
func TestAVolumesFullSize(t *testing.T) {
	full := func() []*node {
		ps := piece(t, "volume")
		info := field(t, ps[frame(t, ps, "208")], "smb2.fs_size_info")
		free := field(t, info, "smb.free_alloc_units")
		actual := *free

		info.Name, free.Name, actual.Name = "smb2.fs_full_size_info", "smb.caller_free_alloc_units", "smb.actual_free_alloc_units"
		info.Nodes = append(info.Nodes, &actual)

		return ps
	}

	other := full()
	for _, n := range []string{"smb.alloc_size64", "smb.caller_free_alloc_units", "smb.actual_free_alloc_units"} {
		if replace(other, n) == 0 {
			t.Fatalf("the piece holds no %s", n)
		}
	}

	if ds := compare(transcribed(t, full(), scripts["volume"]), transcribed(t, other, scripts["volume"])); len(ds) > 0 {
		t.Errorf("they differ: %+v", ds)
	}
}

// A domain's SIDs are its own, and those every domain has are compared. Catches a domain's told as
// a difference, and Everyone taken for one of them.
func TestSIDs(t *testing.T) {
	reference := transcribed(t, piece(t, "descriptor"), scripts["descriptor"])

	for name, c := range map[string]struct {
		from, to string
		differ   bool
	}{
		"another domain's":      {"S-1-5-21-", "S-1-5-21-1-2-3-", false},
		"another than Everyone": {"S-1-1-0", "S-1-5-7", true},
	} {
		t.Run(name, func(t *testing.T) {
			other, n := piece(t, "descriptor"), 0

			var change func(nodes []*node)
			change = func(nodes []*node) {
				for _, f := range nodes {
					if rest, ok := strings.CutPrefix(f.Show, c.from); ok && f.Name == "nt.sid" {
						n++
						f.Show, f.ShowName, f.Value, f.Nodes = c.to+rest, "", "1"+f.Value, nil
					}

					change(f.Nodes)
				}
			}
			change(other)

			if n == 0 {
				t.Fatalf("the piece holds no %s", c.from)
			}

			if ds := compare(reference, transcribed(t, other, scripts["descriptor"])); len(ds) > 0 != c.differ {
				t.Errorf("they differ in %+v, want a difference: %t", ds, c.differ)
			}
		})
	}
}

// A tree's ID is unique in its session alone, and an async ID on its connection. Catches a server
// that counts them from one in each, taken for one that mixes two trees up.
func TestTokensAreOfTheirSession(t *testing.T) {
	in := func(session string, conn int) *message {
		return &message{body: &node{Nodes: []*node{{Name: "smb2.sesid", Show: session}}}, conn: conn, reply: true}
	}
	id := func(value string) *node { return &node{Value: value, Show: value} }

	for name, k := range map[string]kind{"smb2.tid": aTree, "smb2.aid": anAsyncID} {
		counted, random := tokens{}, tokens{}

		for i, step := range []string{"first", "second"} {
			a := counted.text(k, id("01"), step, in(step, i))
			if b := random.text(k, id([]string{"a7", "3c"}[i]), step, in(step, i)); a != b {
				t.Errorf("%s of the %s: %s where each counts from one, %s where they don't", name, step, a, b)
			}
		}
	}
}
