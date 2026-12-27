package wire

import (
	"slices"
	"unicode/utf16"
)

// listOf is a QUERY_DIRECTORY of the directory opened as name for what pattern matches, with room
// for n bytes (MS-SMB2 2.2.33).
func listOf(session, name string, class, flags uint8, pattern string, n uint32) call {
	const nameAt = smb2HeaderLen + 32

	p := encode(utf16.Encode([]rune(pattern)))

	return call{
		session: session, cmd: cmdQueryDirectory, tree: files, file: name,
		body:  encode(uint16(33), [2]uint8{class, flags}, uint32(0)),
		after: encode([2]uint16{nameAt, uint16(len(p))}, n, p), //nolint:gosec // a short name
	}
}

// listing is the script of reading a directory. A server lists in an order of its own, so what a
// page holds is compared only with the rest of its listing.
func listing() script {
	const (
		dir, edge = "listed", "edge"

		restart  = 0x01
		oneEntry = 0x02
		reopen   = 0x10

		idBoth = 0x25
		room   = 1 << 16
		// Every name in edge has three characters, so every entry of it has one size.
		entry = 104 + 2*3
		// Where the entry after it begins, on a multiple of eight.
		next = 112
		// What a reply holds before its entries (MS-SMB2 2.2.34).
		before = 8

		noMore     = "STATUS_NO_MORE_FILES (0x80000006)"
		noSuchFile = "STATUS_NO_SUCH_FILE (0xc000000f)"
	)

	names := []string{`listed\file`, `listed\a longer näme.txt`, `listed\Folder\`, dir + `\`, `edge\e-1`, `edge\e-2`, `edge\e-3`, edge + `\`}
	steps := enter(0, "alice")

	for _, name := range slices.Backward(names) {
		f := file{name: name, how: createIt}
		if n := len(name) - 1; name[n] == '\\' {
			f.name, f.options = name[:n], aDirectory
		}

		steps = append(steps, on(0, once("a new "+f.name, success, f.by("alice"))...)...)
	}

	steps = append(steps, on(0,
		ask("an open to write", success, file{name: names[0], how: openIt}.by("alice")),
		ask("a WRITE", success, writeAt("alice", names[0], 0, "0123456789")),
		ask("its CLOSE", success, shut("alice", names[0])))...)

	// of has the directory in opened for ss alone.
	of := func(in, what string, ss ...send) {
		steps = append(steps, on(0, slices.Concat(
			[]send{ask("an open for "+what, success, file{name: in, how: openIt, access: toRead, options: aDirectory}.by("alice"))},
			ss,
			[]send{ask("the CLOSE after "+what, success, shut("alice", in))})...)...)
	}
	// goesOn goes on with the listing that the step called first began.
	goesOn := func(first string, s send) send {
		s.lists = first
		return s
	}

	for _, c := range []struct {
		name   string
		class  uint8
		answer string
	}{
		{"directory", 0x01, success},
		{"full directory", 0x02, success},
		{"both directory", 0x03, success},
		{"names", 0x0c, success},
		{"ID both directory", idBoth, success},
		{"ID full directory", 0x26, success},
		{"ID extended directory", 0x3c, noClass},
	} {
		of(dir, "class "+c.name,
			ask("class "+c.name, c.answer, listOf("alice", dir, c.class, 0, "*", room)))
	}

	list := func(flags uint8, pattern string, n uint32) call {
		return listOf("alice", edge, idBoth, flags, pattern, n)
	}

	of(edge, "a whole listing",
		ask("a whole listing", success, list(0, "e-*", room)),
		goesOn("a whole listing", ask("its end", noMore, list(0, "e-*", room))))
	// Samba has the eight bytes of the reply before its entries take of the room for them.
	of(edge, "room for one entry", ask("room for one entry", tooShort, list(0, "e-*", entry)))
	of(edge, "a byte less than one entry",
		ask("a byte less than one entry", tooShort, list(0, "e-*", entry-1)),
		ask("the entries after no room", success, list(0, "e-*", room)))
	of(edge, "room for one entry and more",
		ask("room for one entry and more", success, list(0, "e-*", before+entry)),
		goesOn("room for one entry and more", ask("the entries after it", success, list(0, "e-*", room))),
		goesOn("room for one entry and more", ask("the end after it", noMore, list(0, "e-*", room))))
	of(edge, "a byte less than two entries",
		ask("a byte less than two entries", success, list(0, "e-*", next+entry-1)),
		goesOn("a byte less than two entries", ask("the entries after the first", success, list(0, "e-*", room))))
	of(edge, "room for two entries and more",
		ask("room for two entries and more", success, list(0, "e-*", before+next+entry)),
		goesOn("room for two entries and more", ask("the entry after two", success, list(0, "e-*", room))))
	of(edge, "one entry at a time",
		ask("the first entry", success, list(oneEntry, "e-*", room)),
		goesOn("the first entry", ask("the second entry", success, list(oneEntry, "e-*", room))),
		goesOn("the first entry", ask("the third entry", success, list(oneEntry, "e-*", room))),
		goesOn("the first entry", ask("no fourth entry", noMore, list(oneEntry, "e-*", room))))

	of(edge, "a listing to begin again",
		// Which entry comes first is the server's to choose.
		opened(ask("an entry before that", success, list(oneEntry, "e-*", room))),
		ask("a listing begun again", success, list(restart, "e-*", room)),
		ask("the end of that", noMore, list(0, "e-*", room)),
		ask("a listing begun again after its end", success, list(restart, "e-*", room)))
	of(edge, "a new pattern",
		ask("a pattern to replace", success, list(0, "e-*", room)),
		ask("a new pattern", noMore, list(0, "e-2", room)),
		ask("a new pattern from the start", success, list(restart, "e-2", room)),
		ask("a new pattern on a scan begun anew", success, list(reopen, "e-3", room)))

	for _, p := range []struct{ name, pattern, answer string }{
		{"a pattern with no wildcard", "e-2", success},
		{"a pattern in another case", "E-2", success},
		{"a pattern for one character", "e-?", success},
		{"a pattern with the wildcards of DOS", `<"*`, success},
		{"a pattern that matches nothing", "f-*", noSuchFile},
		{"a name that is not there", "e-4", noSuchFile},
	} {
		of(edge, p.name,
			ask(p.name, p.answer, list(0, p.pattern, room)),
			ask(p.name+", again", noMore, list(0, p.pattern, room)))
	}

	of(edge, "a pattern refused",
		ask("an empty pattern", invalid, list(0, "", room)),
		ask("a pattern with a separator", badName, list(0, `e-\*`, room)))
	of(dir, "a listing of a file",
		ask("a file to list", success, file{name: names[0], how: openIt, access: toRead}.by("alice")),
		ask("a listing of a file", notSupported, listOf("alice", names[0], idBoth, 0, "*", room)),
		ask("the CLOSE of the file", success, shut("alice", names[0])))

	return script{"listing", names, steps}
}

// What a QUERY_INFO or a SET_INFO is about, and the parts of a descriptor (MS-SMB2 2.2.37).
const (
	aboutFile       = 1
	aboutVolume     = 2
	aboutDescriptor = 3

	itsOwner = 1
	itsGroup = 2
	itsDACL  = 4
	itsSACL  = 8
)

// Some of the classes (MS-FSCC 2.4).
const (
	basicInfo      = 4
	standardInfo   = 5
	eaSize         = 7
	renameInfo     = 10
	linkInfo       = 11
	disposition    = 13
	positionInfo   = 14
	eaInfo         = 15
	modeInfo       = 16
	allInfo        = 18
	allocationInfo = 19
	endOfFileInfo  = 20
	dispositionEx  = 64
)

// infoOf is a QUERY_INFO of class with room for n bytes, about what is open as name or the volume
// it is on (MS-SMB2 2.2.37).
func infoOf(session, name string, kind, class uint8, about, n uint32) call {
	return call{
		session: session, cmd: cmdQueryInfo, tree: files, file: name,
		body: encode(uint16(41), [2]uint8{kind, class}, n, [2]uint16{}, uint32(0), about, uint32(0)),
	}
}

// info is the script of asking and setting what is known of a file and of its volume.
func info() script {
	const (
		name, moved, linked, other = "described", "moved", "linked", "other"
		room                       = 1 << 12

		tooSmall = "STATUS_BUFFER_TOO_SMALL (0xc0000023)"
	)

	steps := slices.Concat(enter(0, "alice"), on(0,
		ask("a file", success, file{name: name, how: createIt}.by("alice")),
		ask("what it holds", success, writeAt("alice", name, 0, "0123456789")),
		ask("an attribute", success, setInfo("alice", name, aboutFile, eaInfo, 0, encode(uint32(0), [2]uint8{0, 4}, uint16(3), []byte("WIRE\x00yes")))),
		ask("another file", success, file{name: other, how: createIt}.by("alice")),
	))

	add := func(ss ...send) { steps = append(steps, on(0, ss...)...) }

	for _, c := range []struct {
		name        string
		kind, class uint8
		size        uint32
		answer      string
		short       string // the answer with room for one byte less
	}{
		{"basic", aboutFile, basicInfo, 40, success, tooShort},
		{"standard", aboutFile, standardInfo, 24, success, tooShort},
		{"internal", aboutFile, 6, 8, success, tooShort},
		{"the size of the attributes", aboutFile, eaSize, 4, success, tooShort},
		{"access", aboutFile, 8, 4, success, tooShort},
		{"position", aboutFile, positionInfo, 8, success, tooShort},
		{"mode", aboutFile, modeInfo, 4, success, tooShort},
		{"alignment", aboutFile, 17, 4, success, tooShort},
		{"all", aboutFile, allInfo, 100 + 2*10, success, overflow},
		{"streams", aboutFile, 22, 24 + 2*7, success, overflow},
		{"compression", aboutFile, 28, 16, success, tooShort},
		{"network open", aboutFile, 34, 56, success, tooShort},
		{"attribute tag", aboutFile, 35, 8, success, tooShort},
		{"extended attributes", aboutFile, eaInfo, 8 + 5 + 3, success, overflow},
		{"normalized name", aboutFile, 48, 4 + 2*9, success, overflow},
		{"ID", aboutFile, 59, 24, noClass, noClass},

		{"the volume", aboutVolume, 1, 18 + 2*4, success, overflow},
		{"the volume's size", aboutVolume, 3, 24, success, tooShort},
		{"the volume's device", aboutVolume, 4, 8, success, tooShort},
		{"the volume's attributes", aboutVolume, 5, 12 + 2*4, success, overflow},
		{"the volume's quota", aboutVolume, 6, 48, denied, denied},
		{"the volume's full size", aboutVolume, 7, 32, success, tooShort},
		{"the volume's object ID", aboutVolume, 8, 64, success, overflow},
		{"the volume's sectors", aboutVolume, 11, 28, success, tooShort},
	} {
		add(ask(c.name, c.answer, infoOf("alice", name, c.kind, c.class, 0, c.size)),
			ask(c.name+", a byte short", c.short, infoOf("alice", name, c.kind, c.class, 0, c.size-1)))
	}

	get := func(class uint8, n uint32) call { return infoOf("alice", name, aboutFile, class, 0, n) }
	set := func(class uint8, data ...any) call {
		return setInfo("alice", name, aboutFile, class, 0, encode(data...))
	}
	standard := func(after string) send { return ask("standard "+after, success, get(standardInfo, 24)) }

	const (
		created, accessed, written, changed = 0x01d0000000000000, 0x01d1000000000000, 0x01d2000000000000, 0x01d3000000000000

		hidden = 0x2
	)

	add(
		ask("four times and an attribute set", success, set(basicInfo, [4]uint64{created, accessed, written, changed}, [2]uint32{hidden, 0})),
		ask("basic after that", success, get(basicInfo, 40)),
		ask("nothing set", success, set(basicInfo, [4]uint64{}, [2]uint32{})),
		ask("basic after nothing", success, get(basicInfo, 40)),
		ask("a longer end", success, set(endOfFileInfo, uint64(100))),
		standard("after a longer end"),
		ask("a shorter end", success, set(endOfFileInfo, uint64(6))),
		standard("after a shorter end"),
		ask("an allocation", success, set(allocationInfo, uint64(1<<20))),
		standard("after an allocation"),
		ask("an allocation below the end", success, set(allocationInfo, uint64(0))),
		standard("after an allocation below the end"),
		ask("a position", success, set(positionInfo, uint64(7))),
		ask("position after that", success, get(positionInfo, 8)),
		ask("a mode", success, set(modeInfo, uint32(0x2))),
		ask("mode after that", success, get(modeInfo, 4)),
		ask("an attribute's new value", success, set(eaInfo, uint32(0), [2]uint8{0, 4}, uint16(5), []byte("WIRE\x00other"))),
		ask("extended attributes after that", success, get(eaInfo, room)),
		ask("an attribute with no value", success, set(eaInfo, uint32(0), [2]uint8{0, 4}, uint16(0), []byte("WIRE\x00"))),
		ask("the size of the attributes after that", success, get(eaSize, 4)),
	)

	to := func(name string, replace uint8) []any {
		n := encode(utf16.Encode([]rune(name)))
		return []any{[8]uint8{replace}, uint64(0), uint32(len(n)), n} //nolint:gosec // a short name
	}

	add(
		ask("a link", success, set(linkInfo, to(linked, 0)...)),
		standard("after a link"),
		ask("a link to a name that is taken", fileExists, set(linkInfo, to(other, 0)...)),
		ask("a rename", success, set(renameInfo, to(moved, 0)...)),
		ask("all after a rename", success, get(allInfo, room)),
		ask("a rename to a name that is taken", fileExists, set(renameInfo, to(linked, 0)...)),
		ask("a rename to where there is no directory", noPath, set(renameInfo, to(`none\moved`, 0)...)),
		ask("the CLOSE of the other file", success, shut("alice", other)),
		ask("a rename that replaces", success, set(renameInfo, to(other, 1)...)),
		ask("a disposition to delete", success, set(disposition, uint8(1))),
		standard("after that"),
		ask("a disposition to keep", success, set(disposition, uint8(0))),
		standard("after keeping it"),
		ask("an extended disposition to keep", noClass, set(dispositionEx, uint32(0))),
	)

	descriptor := func(about, n uint32) call { return infoOf("alice", name, aboutDescriptor, 0, about, n) }
	describe := func(about uint32, data []byte) call { return setInfo("alice", name, aboutDescriptor, 0, about, data) }

	const (
		selfRelative = 0x8000
		hasDACL      = 0x0004
		headerLen    = 20
	)

	add(
		ask("a DACL", success, describe(itsDACL, encode([2]uint8{1, 0}, uint16(selfRelative|hasDACL), [4]uint32{3: headerLen},
			[2]uint8{2, 0}, [3]uint16{28, 1, 0}, [2]uint8{0, 0}, uint16(20), uint32(toAll), [8]uint8{1, 1, 7: 1}, uint32(0)))),
		ask("the DACL", success, descriptor(itsDACL, headerLen+28)),
		ask("the DACL, a byte short", tooSmall, descriptor(itsDACL, headerLen+28-1)),
		ask("the owner", success, descriptor(itsOwner, headerLen+28)),
		ask("the owner, a byte short", tooSmall, descriptor(itsOwner, headerLen+28-1)),
		ask("the group", success, descriptor(itsGroup, headerLen+28)),
		ask("the SACL with no right to it", denied, descriptor(itsSACL, room)),
		ask("an owner that does not exist", success, describe(itsOwner, encode([2]uint8{1, 0}, uint16(selfRelative), [4]uint32{headerLen},
			[8]uint8{1, 5, 7: 5}, [5]uint32{21, 1, 2, 3, 4}))),
		ask("the owner after that", success, descriptor(itsOwner, room)),
		ask("the CLOSE", success, shut("alice", name)),
	)
	add(once("an open for the SACL", "STATUS_PRIVILEGE_NOT_HELD (0xc0000061)", file{name: other, how: openIt, access: toRead | 0x01000000}.by("alice"))...)

	return script{"info", []string{name, moved, linked, other}, steps}
}
