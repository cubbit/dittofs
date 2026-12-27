package wire

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
)

// What an open asks (MS-SMB2 2.2.13): its CreateDisposition, some of its CreateOptions, and rights.
const (
	supersede   = 0
	openIt      = 1
	createIt    = 2
	openOrMake  = 3
	overwrite   = 4
	overwriteIf = 5

	aDirectory    = 0x00000001
	notADirectory = 0x00000040
	deleteOnClose = 0x00001000

	toRead   = 0x00120089 // FILE_GENERIC_READ
	toWrite  = 0x00120116 // FILE_GENERIC_WRITE
	toDelete = 0x00110080 // DELETE, read attributes, synchronize
	toAll    = 0x001f01ff // FILE_ALL_ACCESS

	shareRead   = 1
	shareWrite  = 2
	shareDelete = 4
	shareAll    = shareRead | shareWrite | shareDelete
)

// More of what the reference answers.
const (
	noFile         = "STATUS_OBJECT_NAME_NOT_FOUND (0xc0000034)"
	fileExists     = "STATUS_OBJECT_NAME_COLLISION (0xc0000035)"
	sharing        = "STATUS_SHARING_VIOLATION (0xc0000043)"
	deletePending  = "STATUS_DELETE_PENDING (0xc0000056)"
	endOfFile      = "STATUS_END_OF_FILE (0xc0000011)"
	isADirectory   = "STATUS_FILE_IS_A_DIRECTORY (0xc00000ba)"
	isNoDirectory  = "STATUS_NOT_A_DIRECTORY (0xc0000103)"
	noPath         = "STATUS_OBJECT_PATH_NOT_FOUND (0xc000003a)"
	unsuccessful   = "STATUS_UNSUCCESSFUL (0xc0000001)"
	notAccepted    = "STATUS_REQUEST_NOT_ACCEPTED (0xc00000d0)"
	noProtocol     = "STATUS_INVALID_OPLOCK_PROTOCOL (0xc00000e3)"
	fileClosed     = "STATUS_FILE_CLOSED (0xc0000128)"
	cancelled      = "STATUS_CANCELLED (0xc0000120)"
	lockNotGranted = "STATUS_LOCK_NOT_GRANTED (0xc0000055)"
	lockConflict   = "STATUS_FILE_LOCK_CONFLICT (0xc0000054)"
	notLocked      = "STATUS_RANGE_NOT_LOCKED (0xc000007e)"
	lockRange      = "STATUS_INVALID_LOCK_RANGE (0xc00001a1)"
	notifyCleanup  = "STATUS_NOTIFY_CLEANUP (0x0000010b)"
	notifyEnum     = "STATUS_NOTIFY_ENUM_DIR (0x0000010c)"
	badName        = "STATUS_OBJECT_NAME_INVALID (0xc0000033)"
	overflow       = "STATUS_BUFFER_OVERFLOW (0x80000005)"
	noClass        = "STATUS_INVALID_INFO_CLASS (0xc0000003)"
	tooShort       = "STATUS_INFO_LENGTH_MISMATCH (0xc0000004)"
)

// A tag is a create context, by its name on the wire (MS-SMB2 2.2.13.2).
type tag struct {
	name string
	data []byte
}

// encodeTags is ts as a CREATE holds them, the last with room for more bytes than its data.
func encodeTags(ts []tag, more int) []byte {
	const (
		head  = 16
		align = 8
	)

	var b []byte

	for i, t := range ts {
		dataAt := roundUp(head+len(t.name), align)
		size, next := len(t.data), roundUp(dataAt+len(t.data), align)

		if i == len(ts)-1 {
			size, next = size+more, 0
		}

		from := len(b)
		b = append(b, encode(struct {
			Next                uint32
			NameOffset, NameLen uint16
			_, DataOffset       uint16
			DataLen             uint32
		}{uint32(next), head, uint16(len(t.name)), 0, uint16(dataAt), uint32(size)})...) //nolint:gosec // a context is short
		b = append(b, t.name...)
		b = append(b, make([]byte, from+dataAt-len(b))...)
		b = append(b, t.data...)

		if next != 0 {
			b = append(b, make([]byte, from+next-len(b))...)
		}
	}

	return b
}

func roundUp(n, to int) int { return (n + to - 1) / to * to }

// A file is what a CREATE in the share files asks for.
type file struct {
	name    string // its path, with \
	how     uint32 // CreateDisposition
	access  uint32 // toAll if none is said
	deny    uint32 // the ShareAccess it withholds
	options uint32
	oplock  uint8
	tags    []tag
	// back is the open whose FileId goes at the end of the last tag's data, with rest after it.
	back string
	rest []byte
	as   string // what its FileId is kept as, if not its name
}

// by is the CREATE of f in session.
func (f file) by(session string) call {
	const structureSize = 57

	head := struct {
		StructureSize                                   uint16
		SecurityFlags, OplockLevel                      uint8
		Impersonation                                   uint32
		_                                               [2]uint64
		Access, Attributes, Share, Disposition, Options uint32
		NameOffset, NameLength                          uint16
		ContextsOffset, ContextsLength                  uint32
	}{
		StructureSize: structureSize,
		OplockLevel:   f.oplock,
		Impersonation: 2,
		Access:        f.access,
		Share:         shareAll &^ f.deny,
		Disposition:   f.how,
		Options:       f.options,
	}
	if f.access == 0 {
		head.Access = toAll
	}

	name := encode(utf16.Encode([]rune(f.name)))
	at := smb2HeaderLen + binary.Size(head)
	head.NameOffset, head.NameLength = uint16(at), uint16(len(name)) //nolint:gosec // a short name

	more := len(f.rest)
	if f.back != "" {
		more += fileIDLen
	}

	tags := encodeTags(f.tags, more)
	if len(tags) > 0 {
		name = append(name, make([]byte, roundUp(len(name), 8)-len(name))...)
		head.ContextsOffset, head.ContextsLength = uint32(at+len(name)), uint32(len(tags)+more) //nolint:gosec // a few hundred bytes
	}

	if len(name) == 0 {
		name = []byte{0} // the buffer is never empty
	}

	keep := f.as
	if keep == "" {
		keep = f.name
	}

	return call{
		session: session, cmd: cmdCreate, tree: files, body: encode(head, name, tags), file: f.back, after: f.rest,
		keep: func(r *client, m smbclient.Message) {
			if len(m.Body) >= fileIDAt+fileIDLen {
				r.files[keep] = m.Body[fileIDAt:][:fileIDLen]
			}
		},
	}
}

// A link is one request of a chain, with the step it is.
type link struct {
	name, answer string
	call         call
}

// together is ls sent as one chain, each a step.
func together(ls ...link) []send {
	var (
		sends []send
		ks    []call
	)

	for _, l := range ls {
		ks = append(ks, l.call)
		sends = append(sends, send{step{name: l.name}, nil, l.answer})
	}

	sends[0].do = chain(ks...)

	return sends
}

// once is the step called name, an open, with a CLOSE of what it opened chained to it. The CLOSE
// of an open refused is refused alike.
func once(name, answer string, k call) []send {
	k.keep = nil // it is closed by the time another step could use it
	return together(link{name, answer, k}, link{name + ", closed", answer, shut(k.session, previous)})
}

// enter has user signed in on connection conn, in the share files.
func enter(conn int, user string) []send {
	const enough = 32 // for every chain

	k := connect(user, files)
	k.credits = enough

	return append(opening(conn, user), on(conn, opened(ask(user+"'s share", success, k)))...)
}

// readAt is a READ of n bytes at offset at, that has to get least of them (MS-SMB2 2.2.19).
func readAt(session, name string, at uint64, n, least uint32) call {
	const dataAt = 0x50

	return call{
		session: session, cmd: cmdRead, tree: files, file: name,
		body:  encode(uint16(49), [2]uint8{dataAt, 0}, n, at),
		after: encode(least, [3]uint32{}, uint8(0)),
	}
}

// writeAt is a WRITE of data at offset at (MS-SMB2 2.2.21).
func writeAt(session, name string, at uint64, data string) call {
	const dataAt = smb2HeaderLen + 48

	return call{
		session: session, cmd: cmdWrite, tree: files, file: name,
		body:  encode([2]uint16{49, dataAt}, uint32(len(data)), at), //nolint:gosec // a few bytes
		after: encode([4]uint32{}, []byte(data)),
	}
}

// flush is a FLUSH (MS-SMB2 2.2.17).
func flush(session, name string) call {
	return call{session: session, cmd: cmdFlush, tree: files, file: name, body: encode([2]uint16{24, 0}, uint32(0))}
}

// heard is do, once the break on its way to the step's connection has come.
func heard(do action) action {
	return func(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
		if _, err := r.await(ctx, c, unsolicited, true); err != nil {
			return 0, fmt.Errorf("%w: no break came: %w", errUnmet, err)
		}

		delete(r.got, request{c, unsolicited})

		return do(ctx, r, c)
	}
}

// settled is do, and then the final response of the request that waited for it.
func settled(do action) action {
	return func(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
		id, err := do(ctx, r, c)
		if err != nil {
			return id, err
		}

		for q, m := range r.got {
			if m.Status == statusPending {
				_, err = r.await(ctx, q.conn, q.id, false)
				break
			}
		}

		return id, err
	}
}

// opens is the script of CREATE, and of reading and writing what it opened.
func opens() script {
	const (
		a, dir, text = "a", "dir", "0123456789"
		held, doomed = "held", "doomed"
	)

	names := []string{a, dir + `\`, "text", held, doomed, "chained"}
	steps := slices.Concat(enter(0, "alice"), enter(1, "bob"),
		on(0, once("a file", success, file{name: a, how: openOrMake}.by("alice"))...),
		on(0, once("a directory", success, file{name: dir, how: openOrMake, options: aDirectory}.by("alice"))...))

	for how, d := range []struct{ name, missing, existing string }{
		{"supersede", success, success},
		{"open", noFile, success},
		{"create", success, fileExists},
		{"open or create", success, success},
		{"overwrite", noFile, success},
		{"overwrite or create", success, success},
	} {
		missing := fmt.Sprintf("new-%d", how)
		names = append(names, missing)
		how := uint32(how) //nolint:gosec // at most 5
		steps = append(steps, on(0, once(d.name+", no such file", d.missing, file{name: missing, how: how}.by("alice"))...)...)
		steps = append(steps, on(0, once(d.name+", a file there", d.existing, file{name: a, how: how}.by("alice"))...)...)
	}

	for _, o := range []struct {
		name, file string
		options    uint32
		answer     string
	}{
		{"a directory asked of a file", a, aDirectory, isNoDirectory},
		{"a file asked of a directory", dir, notADirectory, isADirectory},
		{"a directory asked of one", dir, aDirectory, success},
		{"a file asked of one", a, notADirectory, success},
		{"both asked", a, aDirectory | notADirectory, invalid},
		{"write through", a, 0x2, success},
		{"sequential only", a, 0x4, success},
		{"no buffering", a, 0x8, success},
		{"synchronous, alertable", a, 0x10, success},
		{"synchronous, not alertable", a, 0x20, success},
		{"no knowledge of attributes", a, 0x200, success},
		{"random access", a, 0x800, success},
		{"by file ID", a, 0x2000, notSupported},
		{"for backup", a, 0x4000, success},
		{"no compression", a, 0x8000, success},
		{"a filter's oplock", a, 0x100000, invalid},
		{"the reparse point", a, 0x200000, success},
		{"no recall", a, 0x400000, success},
		{"an unknown option", a, 0x01000000, invalid},
	} {
		steps = append(steps, on(0, once(o.name, o.answer, file{name: o.file, how: openIt, options: o.options}.by("alice"))...)...)
	}

	steps = append(steps, on(0, once("a name that starts with a separator", invalid, file{name: `\a`, how: openIt}.by("alice"))...)...)
	steps = append(steps, on(0, once("a name with a wildcard", badName, file{name: `a*`, how: openIt}.by("alice"))...)...)
	steps = append(steps, on(0, once("a file under a file", noPath, file{name: `a\b`, how: openIt}.by("alice"))...)...)

	var (
		size     = encode(uint64(1 << 20))
		instance = "\x45\xbc\xa6\x6a\xef\xa7\xf7\x4a\x90\x08\xfa\x46\x2e\x14\x4d\x74"
		version  = "\xb9\x82\xd0\xb7\x3b\x56\x07\x4f\xa0\x7b\x52\x4a\x81\x16\xa0\x10"
		disk     = "\x9c\xcb\xcf\x9e\x04\xc1\xe6\x43\x98\x0e\x15\x8d\xa1\xf6\xec\x83"
		mine     = [16]byte{0: 0xa1}
		// Everyone may do everything (MS-DTYP 2.4.6).
		everyone = encode([2]uint8{1, 0}, uint16(0x8004), [4]uint32{3: 20},
			[2]uint8{2, 0}, [3]uint16{28, 1, 0}, [2]uint8{0, 0}, uint16(20), uint32(toAll), [8]uint8{1, 1, 7: 1}, uint32(0))
		// user.wire = "yes" (MS-FSCC 2.4.16).
		attribute = encode(uint32(0), [2]uint8{0, 4}, uint16(3), []byte("WIRE\x00yes"))
	)

	for i, c := range []struct {
		name   string
		tags   []tag
		answer string
	}{
		{"maximal access", []tag{{"MxAc", nil}}, success},
		{"the ID on disk", []tag{{"QFid", nil}}, success},
		{"an allocation size", []tag{{"AlSi", size}}, success},
		{"a security descriptor", []tag{{"SecD", everyone}}, success},
		{"extended attributes", []tag{{"ExtA", attribute}}, success},
		{"a time there is no snapshot of", []tag{{"TWrp", encode(uint64(0x01d0000000000000))}}, success},
		{"an application's instance", []tag{{instance, encode([2]uint16{20, 0}, mine)}}, success},
		{"an application's instance and its version", []tag{
			{instance, encode([2]uint16{20, 0}, mine)}, {version, encode([2]uint16{24, 0}, uint32(0), [2]uint64{0, 1})},
		}, success},
		{"a shared virtual disk", []tag{{disk, append(encode(uint32(1)), make([]byte, 164)...)}}, success},
		{"a context no one knows", []tag{{"Wire", []byte("whatever")}}, success},
		{"a context twice", []tag{{"MxAc", nil}, {"MxAc", nil}}, success},
	} {
		made := fmt.Sprintf("tagged-%d", i)
		names = append(names, made)
		steps = append(steps, on(0, once(c.name, c.answer, file{name: made, how: openOrMake, tags: c.tags}.by("alice"))...)...)
	}

	return script{"open", names, slices.Concat(steps,
		on(0, ask("an open that shares nothing", success, file{name: held, how: openOrMake, access: toRead, deny: shareAll}.by("alice"))),
		on(1, once("another's open of it", sharing, file{name: held, how: openIt, access: toRead}.by("bob"))...),
		on(0, ask("its CLOSE", success, shut("alice", held)),
			ask("an open that shares reading", success, file{name: held, how: openIt, access: toRead, deny: shareWrite | shareDelete}.by("alice"))),
		on(1, once("another's open to read", success, file{name: held, how: openIt, access: toRead}.by("bob"))...),
		on(1, once("another's open to write", sharing, file{name: held, how: openIt, access: toWrite}.by("bob"))...),
		on(1, once("another's open to delete", sharing, file{name: held, how: openIt, access: toDelete}.by("bob"))...),
		on(1, once("another's open that shares no reading", sharing, file{name: held, how: openIt, access: toRead, deny: shareRead}.by("bob"))...),
		on(0, once("one's own open to write", sharing, file{name: held, how: openIt, access: toWrite}.by("alice"))...),
		on(0, ask("the second CLOSE", success, shut("alice", held)),
			ask("a CLOSE of what is closed", fileClosed, shut("alice", held))),

		on(0, ask("an open that deletes on close", success, file{name: doomed, how: openOrMake, options: deleteOnClose, as: "alice's"}.by("alice"))),
		on(1, ask("another's open before that", success, file{name: doomed, how: openIt, access: toRead, as: "bob's"}.by("bob"))),
		on(0, ask("the CLOSE that deletes", success, shut("alice", "alice's"))),
		on(0, once("an open of what is to go", deletePending, file{name: doomed, how: openIt}.by("alice"))...),
		on(1, ask("the last CLOSE", success, shut("bob", "bob's"))),
		on(0, once("an open of what is gone", noFile, file{name: doomed, how: openIt}.by("alice"))...),
		on(0, once("delete on close with no right to", invalid, file{name: a, how: openIt, access: toRead, options: deleteOnClose}.by("alice"))...),

		on(0, together(
			link{"a chain, CREATE", success, file{name: "chained", how: openOrMake}.by("alice")},
			link{"a chain, WRITE", success, writeAt("alice", previous, 0, text)},
			link{"a chain, FLUSH", success, flush("alice", previous)},
			link{"a chain, READ", success, readAt("alice", previous, 0, 4, 0)},
			link{"a chain, CLOSE", success, shut("alice", previous)})...),

		on(0,
			ask("a file to read", success, file{name: "text", how: openOrMake}.by("alice")),
			ask("a WRITE", success, writeAt("alice", "text", 0, text)),
			ask("a READ", success, readAt("alice", "text", 2, 4, 0)),
			ask("a READ across the end", success, readAt("alice", "text", 8, 4, 0)),
			ask("a READ past the end", endOfFile, readAt("alice", "text", 100, 4, 0)),
			ask("a READ of nothing", success, readAt("alice", "text", 0, 0, 0)),
			ask("a READ that has to get more", endOfFile, readAt("alice", "text", 8, 4, 4)),
			ask("a WRITE of nothing", success, writeAt("alice", "text", 0, "")),
			ask("a WRITE past the end", success, writeAt("alice", "text", 100, text)),
			ask("a READ of the hole", success, readAt("alice", "text", 50, 4, 0)),
			ask("a FLUSH", success, flush("alice", "text")),
			ask("the file's CLOSE", success, shut("alice", "text"))),
	)}
}

// The oplock levels (MS-SMB2 2.2.13) and the caching a lease grants (2.2.13.2.8).
const (
	levelII    = 0x01
	exclusive  = 0x08
	batch      = 0x09
	levelLease = 0xff

	mayRead   = 1
	mayHandle = 2
	mayWrite  = 4
	mayAll    = mayRead | mayHandle | mayWrite
)

// key is the n'th lease key of a script.
func key(n byte) [16]byte { return [16]byte{0: n, 15: 0xfe} }

// leaseV1 and leaseV2 ask for state under the n'th key (MS-SMB2 2.2.13.2.8, 2.2.13.2.10).
func leaseV1(n byte, state uint32) tag {
	return tag{"RqLs", encode(key(n), state, uint32(0), uint64(0))}
}

func leaseV2(n byte, state uint32) tag {
	return tag{"RqLs", encode(key(n), state, uint32(0), uint64(0), [16]byte{}, [2]uint16{0, 0})}
}

// yield acknowledges the break of the n'th key's lease with state (MS-SMB2 2.2.24.2).
func yield(session string, n byte, state uint32) call {
	return call{session: session, cmd: cmdOplockBreak, tree: files, body: encode([2]uint16{36, 0}, uint32(0), key(n), state, uint64(0))}
}

// release acknowledges the break of the oplock of the open called name with level (MS-SMB2 2.2.24.1).
func release(session, name string, level uint8) call {
	return call{session: session, cmd: cmdOplockBreak, tree: files, file: name, body: encode(uint16(24), [2]uint8{level, 0}, uint32(0))}
}

// leases is the script of what a client may cache, and of taking that back.
func leases() script {
	names := []string{"up", "one", "two", "leased", "batch", "wrong", "read", `folder\`}
	steps := slices.Concat(enter(0, "alice"), enter(1, "bob"))

	n := byte(0)

	for version, ask := range []func(byte, uint32) tag{leaseV1, leaseV2} {
		for state := range uint32(mayAll + 1) {
			n++

			name := fmt.Sprintf("version %d, state %d", version+1, state)
			made := fmt.Sprintf("v%d-%d", version+1, state)
			names = append(names, made)
			steps = append(steps, on(0, once(name, success, file{name: made, how: openOrMake, oplock: levelLease, tags: []tag{ask(n, state)}}.by("alice"))...)...)
		}
	}

	for _, o := range []struct {
		name  string
		level uint8
	}{{"level II", levelII}, {"an exclusive oplock", exclusive}, {"a batch oplock", batch}, {"a lease with no context", levelLease}} {
		made := strings.ReplaceAll(o.name, " ", "-")
		names = append(names, made)
		steps = append(steps, on(0, once(o.name, success, file{name: made, how: openOrMake, oplock: o.level}.by("alice"))...)...)
	}

	leased := func(name string, how uint32, t tag, as string) file {
		return file{name: name, how: how, oplock: levelLease, tags: []tag{t}, as: as}
	}

	const (
		upgraded, shared, broken, readers = 40, 41, 42, 43
	)

	readBack := file{name: "leased", how: openIt, as: "bob's"}.by("bob")
	readBack.waits = true

	toBatch := file{name: "batch", how: openIt, as: "bob's batch"}.by("bob")
	toBatch.waits = true

	toWrong := file{name: "wrong", how: openIt, as: "bob's wrong"}.by("bob")
	toWrong.waits = true

	breaks := func(name string, k call) send {
		return send{step{name: name, waits: k.waits, breaks: []int{0}, trails: !k.waits}, k.send, success}
	}

	return script{"lease", names, slices.Concat(steps,
		on(0, once("a lease on a directory", success, file{name: "folder", how: openOrMake, options: aDirectory, oplock: levelLease, tags: []tag{leaseV2(30, mayRead|mayHandle)}}.by("alice"))...),

		on(0,
			ask("a lease to read", success, leased("up", openOrMake, leaseV2(upgraded, mayRead), "").by("alice")),
			ask("an upgrade of it", success, leased("up", openIt, leaseV2(upgraded, mayAll), "up again").by("alice")),
			ask("less than it has", success, leased("up", openIt, leaseV2(upgraded, mayRead), "up a third time").by("alice")),
			ask("the first CLOSE", success, shut("alice", "up")),
			ask("the second CLOSE", success, shut("alice", "up again")),
			ask("the third CLOSE", success, shut("alice", "up a third time")),

			ask("a key's file", success, leased("one", openOrMake, leaseV2(shared, mayAll), "").by("alice"))),
		on(0, once("the key on another file", invalid, leased("two", openOrMake, leaseV2(shared, mayAll), "").by("alice"))...),
		on(0, ask("the CLOSE of the key's file", success, shut("alice", "one")),

			ask("a lease to break", success, leased("leased", openOrMake, leaseV2(broken, mayAll), "").by("alice"))),
		on(1, breaks("an open that breaks it", readBack)),
		on(0,
			send{step{name: "an acknowledgement of too much"}, heard(yield("alice", broken, mayAll).send), notAccepted},
			send{step{name: "the acknowledgement"}, settled(yield("alice", broken, mayRead|mayHandle).send), success},
			ask("a second acknowledgement", unsuccessful, yield("alice", broken, mayRead|mayHandle))),
		on(1, breaks("a WRITE that breaks the rest", writeAt("bob", "bob's", 0, "bob"))),
		on(0,
			send{step{name: "its acknowledgement"}, heard(yield("alice", broken, 0).send), success},
			ask("the CLOSE of the lease", success, shut("alice", "leased"))),
		on(1, ask("the CLOSE of the open that broke it", success, shut("bob", "bob's"))),

		on(0, ask("a lease that needs no acknowledgement", success, leased("read", openOrMake, leaseV1(readers, mayRead), "").by("alice"))),
		on(1, ask("another's open beside it", success, file{name: "read", how: openIt, as: "bob's read"}.by("bob")),
			breaks("a WRITE that breaks it", writeAt("bob", "bob's read", 0, "bob"))),
		on(0,
			send{step{name: "a CLOSE after the break"}, heard(shut("alice", "read").send), success}),
		on(1, ask("the CLOSE of the writer", success, shut("bob", "bob's read"))),

		on(0, ask("a batch oplock to break", success, file{name: "batch", how: openOrMake, oplock: batch}.by("alice"))),
		on(1, breaks("an open that breaks the oplock", toBatch)),
		on(0,
			send{step{name: "the oplock's acknowledgement"}, heard(settled(release("alice", "batch", levelII).send)), success},
			ask("the oplock's second acknowledgement", noProtocol, release("alice", "batch", levelII)),
			ask("the CLOSE of the oplock", success, shut("alice", "batch"))),
		on(1, ask("the CLOSE of its breaker", success, shut("bob", "bob's batch"))),

		on(0, ask("a second batch oplock", success, file{name: "wrong", how: openOrMake, oplock: batch}.by("alice"))),
		on(1, breaks("an open that breaks that", toWrong)),
		on(0,
			send{step{name: "an oplock kept"}, heard(release("alice", "wrong", batch).send), invalid},
			send{step{name: "a CLOSE in place of the acknowledgement"}, settled(shut("alice", "wrong").send), success}),
		on(1, ask("the CLOSE of the second breaker", success, shut("bob", "bob's wrong"))),
	)}
}

// durable is the script of opens that outlive their connection.
func durable() script {
	const persistent = 2

	id := func(n byte) [16]byte { return [16]byte{0: n, 15: 0xfd} }
	v1 := tag{"DHnQ", make([]byte, fileIDLen)}
	v2 := func(n byte, flags uint32) tag { return tag{"DH2Q", encode(uint32(0), flags, uint64(0), id(n))} }
	backV1 := tag{"DHnC", nil}
	backV2 := tag{"DH2C", nil}
	rest := func(n byte) []byte { return encode(id(n), uint32(0)) }

	const (
		one, two, leasedOne, leasedTwo = "one", "two", "leased-one", "leased-two"
		plain, asked, over             = "plain", "asked", "over"
		first, second                  = 50, 51
	)

	again := "alice again"
	all := []tag{leaseV2(second, mayAll)}

	return script{"durable", []string{one, two, leasedOne, leasedTwo, plain, asked, over}, slices.Concat(
		enter(0, "alice"),
		on(0, once("durable with no caching", success, file{name: plain, how: openOrMake, tags: []tag{v1}}.by("alice"))...),
		on(0, once("durable with a lease to read", success, file{name: plain, how: openOrMake, oplock: levelLease, tags: []tag{leaseV1(first+9, mayRead), v1}}.by("alice"))...),
		on(0, once("persistent on a share that is not", success, file{name: asked, how: openOrMake, oplock: batch, tags: []tag{v2(9, persistent)}}.by("alice"))...),
		on(0, once("both versions asked", invalid, file{name: asked, how: openOrMake, oplock: batch, tags: []tag{v1, v2(8, 0)}}.by("alice"))...),
		on(0,
			ask("one to close", success, file{name: over, how: openOrMake, oplock: batch, tags: []tag{v1}}.by("alice")),
			ask("its CLOSE", success, shut("alice", over)),
			ask("durable, version 1", success, file{name: one, how: openOrMake, oplock: batch, tags: []tag{v1}}.by("alice")),
			ask("durable, version 2", success, file{name: two, how: openOrMake, oplock: batch, tags: []tag{v2(2, 0)}}.by("alice")),
			ask("durable, version 1 and a lease", success, file{name: leasedOne, how: openOrMake, oplock: levelLease, tags: []tag{leaseV1(first, mayAll), v1}}.by("alice")),
			ask("durable, version 2 and a lease", success, file{name: leasedTwo, how: openOrMake, oplock: levelLease, tags: append(slices.Clone(all), v2(4, 0))}.by("alice"))),

		// The first connection says nothing more, as when a network goes. The server learns that it
		// is gone from the session that takes its session's place.
		on(1, opened(hello("the client's second connection", 1))),
		on(1, signsIn("the sign-in on it", again, success, instead("alice"))...),
		on(1, opened(ask("its share", success, inShare(again)))),
		on(1, once("a reconnect to what is closed", noFile, file{name: over, how: openIt, oplock: batch, tags: []tag{backV1}, back: over}.by(again))...),
		enter(2, "bob"),
		on(2, once("another user's reconnect", noFile, file{name: one, how: openIt, oplock: batch, tags: []tag{backV1}, back: one}.by("bob"))...),
		on(1,
			ask("a reconnect, version 1", success, file{name: one, how: openIt, oplock: batch, tags: []tag{backV1}, back: one}.by(again)),
			ask("a READ after it", endOfFile, readAt(again, one, 0, 4, 0)),
			ask("a CLOSE after it", success, shut(again, one)),
			ask("a reconnect, version 2", success, file{name: two, how: openIt, oplock: batch, tags: []tag{backV2}, back: two, rest: rest(2)}.by(again)),
			ask("the CLOSE of version 2", success, shut(again, two)),
			ask("a reconnect, version 1 and a lease", success, file{name: leasedOne, how: openIt, oplock: levelLease, tags: []tag{leaseV1(first, mayAll), backV1}, back: leasedOne}.by(again)),
			ask("the CLOSE of version 1 and a lease", success, shut(again, leasedOne))),
		on(1, once("a reconnect with another key", noFile, file{name: leasedTwo, how: openIt, oplock: levelLease, tags: []tag{leaseV2(first+8, mayAll), backV2}, back: leasedTwo, rest: rest(4)}.by(again))...),
		on(1, once("a reconnect with another CreateGuid", noFile, file{name: leasedTwo, how: openIt, oplock: levelLease, tags: append(slices.Clone(all), backV2), back: leasedTwo, rest: rest(7)}.by(again))...),
		on(1,
			ask("a reconnect, version 2 and a lease", success, file{name: leasedTwo, how: openIt, oplock: levelLease, tags: append(slices.Clone(all), backV2), back: leasedTwo, rest: rest(4)}.by(again)),
			ask("the CLOSE of version 2 and a lease", success, shut(again, leasedTwo))),
	)}
}

// inShare is a TREE_CONNECT to the share files that asks for enough credits for every chain.
func inShare(session string) call {
	k := connect(session, files)
	k.credits = 32

	return k
}

// A span is one element of a LOCK (MS-SMB2 2.2.26.1).
type span struct {
	at, n uint64
	how   uint32
	_     uint32
}

const (
	sharedLock    = 1
	exclusiveLock = 2
	unlock        = 4
	atOnce        = 0x10
)

// lockAt is a LOCK of spans (MS-SMB2 2.2.26).
func lockAt(session, name string, spans ...span) call {
	return call{
		session: session, cmd: cmdLock, tree: files, file: name,
		body: encode([2]uint16{48, uint16(len(spans))}, uint32(0)), after: encode(spans), //nolint:gosec // a few
	}
}

// locks is the script of byte-range locks.
func locks() script {
	const (
		name  = "locked"
		mine  = "alice's"
		yours = "bob's"
	)

	alice := func(spans ...span) call { return lockAt("alice", mine, spans...) }
	bob := func(spans ...span) call { return lockAt("bob", yours, spans...) }
	waits := func(name, answer string, k call) send {
		k.waits = true
		return ask(name, answer, k)
	}

	return script{"lock", []string{name}, slices.Concat(
		enter(0, "alice"), enter(1, "bob"),
		on(0, ask("alice's open", success, file{name: name, how: openOrMake, as: mine}.by("alice")),
			ask("what it holds", success, writeAt("alice", mine, 0, strings.Repeat("0123456789", 20)))),
		on(1, ask("bob's open", success, file{name: name, how: openIt, as: yours}.by("bob"))),

		on(0, ask("a shared lock", success, alice(span{at: 0, n: 10, how: sharedLock | atOnce}))),
		on(1,
			ask("a shared lock beside it", success, bob(span{at: 5, n: 10, how: sharedLock | atOnce})),
			ask("an exclusive lock over both", lockNotGranted, bob(span{at: 0, n: 20, how: exclusiveLock | atOnce})),
			ask("a WRITE to the shared range", lockConflict, writeAt("bob", yours, 0, "bob")),
			ask("an unlock", success, bob(span{at: 5, n: 10, how: unlock}))),
		on(0,
			ask("the other unlock", success, alice(span{at: 0, n: 10, how: unlock})),
			ask("an exclusive lock", success, alice(span{at: 100, n: 10, how: exclusiveLock | atOnce}))),
		on(1,
			ask("a READ of the locked range", lockConflict, readAt("bob", yours, 100, 4, 0)),
			ask("a READ beside it", success, readAt("bob", yours, 110, 4, 0)),
			waits("a lock that waits", success, bob(span{at: 105, n: 10, how: exclusiveLock}))),
		on(0,
			send{step{name: "the unlock it waits for"}, settled(alice(span{at: 100, n: 10, how: unlock}).send), success},
			waits("a lock that waits in vain", cancelled, alice(span{at: 100, n: 10, how: exclusiveLock})),
			send{step{name: "CANCEL"}, cancel("alice"), absent}),
		on(1, ask("the unlock after that", success, bob(span{at: 105, n: 10, how: unlock})),
			ask("a lock in the way of a list", success, bob(span{at: 50, n: 10, how: exclusiveLock | atOnce}))),
		on(0,
			ask("a list of ranges", success, alice(span{at: 20, n: 5, how: exclusiveLock | atOnce}, span{at: 30, n: 5, how: sharedLock | atOnce})),
			ask("a list with one that conflicts", lockNotGranted, alice(span{at: 40, n: 5, how: exclusiveLock | atOnce}, span{at: 50, n: 5, how: exclusiveLock | atOnce}))),
		on(1, ask("the range before the one that did", success, bob(span{at: 40, n: 5, how: exclusiveLock | atOnce}))),
		on(0,
			ask("a list of unlocks", success, alice(span{at: 20, n: 5, how: unlock}, span{at: 30, n: 5, how: unlock})),
			ask("an unlock of what is not held", notLocked, alice(span{at: 20, n: 5, how: unlock})),
			ask("an unlock of a part", notLocked, alice(span{at: 41, n: 1, how: unlock})),
			ask("a lock of no length", success, alice(span{at: 60, n: 0, how: exclusiveLock | atOnce})),
			ask("its unlock", success, alice(span{at: 60, n: 0, how: unlock})),
			ask("a lock past the last offset", lockRange, alice(span{at: 1<<64 - 1, n: 2, how: exclusiveLock | atOnce})),
			ask("a list that locks and unlocks", invalid, alice(span{at: 70, n: 5, how: exclusiveLock | atOnce}, span{at: 70, n: 5, how: unlock})),
			ask("both kinds of lock at once", invalid, alice(span{at: 70, n: 5, how: sharedLock | exclusiveLock | atOnce})),
			ask("a list that may wait", invalid, alice(span{at: 70, n: 5, how: exclusiveLock}, span{at: 80, n: 5, how: exclusiveLock})),
			ask("an empty list", invalid, alice()),
			ask("alice's CLOSE", success, shut("alice", mine))),
		on(1, ask("bob's CLOSE", success, shut("bob", yours))),
	)}
}

// watchFor is a CHANGE_NOTIFY on the directory opened as name for what filter names, with room for n
// bytes (MS-SMB2 2.2.35).
func watchFor(session, name string, filter uint32, below bool, n uint32) call {
	flags := uint16(0)
	if below {
		flags = 1
	}

	return call{
		session: session, cmd: cmdChangeNotify, tree: files, file: name, waits: true,
		body: encode([2]uint16{32, flags}, n), after: encode([2]uint32{filter, 0}),
	}
}

// setInfo is a SET_INFO of class (MS-SMB2 2.2.39).
func setInfo(session, name string, kind, class uint8, about uint32, data []byte) call {
	const dataAt = smb2HeaderLen + 32

	return call{
		session: session, cmd: cmdSetInfo, tree: files, file: name,
		body:  encode(uint16(33), [2]uint8{kind, class}, uint32(len(data)), [2]uint16{dataAt, 0}, about), //nolint:gosec // short
		after: data,
	}
}

// notify is the script of watching a directory.
func notify() script {
	const (
		dir, sub, name = "watched", `watched\sub`, `watched\file`
		room           = 4096

		fileNames, directoryNames, attributes, size, lastWrite, creation, eas, security = 1, 2, 4, 8, 0x10, 0x40, 0x80, 0x100

		hidden = 2
	)

	inDir := file{name: dir, how: openIt, options: aDirectory, access: toRead}
	set := func(kind, class uint8, about uint32, data []byte) call {
		return setInfo("bob", name, kind, class, about, data)
	}

	steps := slices.Concat(enter(0, "alice"), enter(1, "bob"),
		on(0, once("the directory", success, file{name: dir, how: openOrMake, options: aDirectory}.by("alice"))...))

	watches := func(what, answer string, k call, change ...send) {
		steps = append(steps, on(0,
			ask("an open to watch "+what, success, inDir.by("alice")),
			ask("a watch of "+what, answer, k))...)
		steps = append(steps, change...)
		steps = append(steps, on(0, ask("the CLOSE after "+what, success, shut("alice", dir)))...)
	}
	changes := func(name string, k call) []send {
		return on(1, send{step{name: name}, settled(k.send), success})
	}

	watches("new files", success, watchFor("alice", dir, fileNames, false, room),
		changes("a new file", file{name: name, how: createIt}.by("bob"))...)

	for _, c := range []struct {
		name, change string
		filter       uint32
		k            call
	}{
		{"attributes", "a hidden file", attributes, set(aboutFile, basicInfo, 0, encode([4]uint64{}, [2]uint32{hidden, 0}))},
		{"sizes", "a longer file", size, set(aboutFile, endOfFileInfo, 0, encode(uint64(100)))},
		{"times of writing", "another time of writing", lastWrite, set(aboutFile, basicInfo, 0, encode([4]uint64{2: 0x01d0000000000000}, [2]uint32{}))},
		{"times of creation", "another time of creation", creation, set(aboutFile, basicInfo, 0, encode([4]uint64{0: 0x01d0000000000000}, [2]uint32{}))},
		{"extended attributes", "a new attribute", eas, set(aboutFile, eaInfo, 0, encode(uint32(0), [2]uint8{0, 4}, uint16(3), []byte("WIRE\x00yes")))},
		{"descriptors", "another descriptor", security, set(aboutDescriptor, 0, itsDACL, encode([2]uint8{1, 0}, uint16(0x8004), [4]uint32{3: 20},
			[2]uint8{2, 0}, [3]uint16{28, 1, 0}, [2]uint8{0, 0}, uint16(20), uint32(toAll), [8]uint8{1, 1, 7: 1}, uint32(0)))},
	} {
		watches(c.name, success, watchFor("alice", dir, c.filter, false, room), changes(c.change, c.k)...)
	}

	steps = append(steps, on(1, ask("the CLOSE of the file", success, shut("bob", name)))...)

	watches("new directories", success, watchFor("alice", dir, directoryNames, false, room),
		changes("a new directory", file{name: sub, how: createIt, options: aDirectory}.by("bob"))...)
	steps = append(steps, on(1, ask("the CLOSE of the directory", success, shut("bob", sub)))...)

	watches("what is below", success, watchFor("alice", dir, fileNames, true, room),
		changes("a new file below", file{name: sub + `\deep`, how: createIt, as: "deep"}.by("bob"))...)
	steps = append(steps, on(1, ask("the CLOSE of the file below", success, shut("bob", "deep")))...)

	watches("what goes", success, watchFor("alice", dir, fileNames, true, room), slices.Concat(
		on(1, ask("an open that deletes", success, file{name: sub + `\deep`, how: openIt, options: deleteOnClose, as: "deep"}.by("bob"))),
		changes("the CLOSE that deletes", shut("bob", "deep")))...)

	const long = `watched\a-name-too-long-for-the-buffer`

	watches("more than there is room for", notifyEnum, watchFor("alice", dir, fileNames, false, 16),
		changes("a long name", file{name: long, how: createIt, as: "long"}.by("bob"))...)
	steps = append(steps, on(1, ask("the CLOSE of the long name", success, shut("bob", "long")))...)

	watches("nothing", cancelled, watchFor("alice", dir, fileNames, false, room),
		on(0, send{step{name: "CANCEL"}, cancel("alice"), absent})...)

	ofAFile := watchFor("alice", "long", fileNames, false, room)
	ofAFile.waits = false // it is refused at once

	steps = append(steps, on(0,
		ask("an open to close under a watch", success, inDir.by("alice")),
		ask("a watch that is left", notifyCleanup, watchFor("alice", dir, fileNames, false, room)),
		send{step{name: "the CLOSE under it"}, settled(shut("alice", dir).send), success},
		ask("a file to watch", success, file{name: long, how: openIt, as: "long"}.by("alice")),
		ask("a watch of a file", invalid, ofAFile),
		ask("the CLOSE of the file watched", success, shut("alice", "long")))...)

	return script{"notify", []string{sub + `\deep`, sub + `\`, name, long, dir + `\`}, steps}
}
