package wire

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// control is an IOCTL for code on what is open as name (MS-SMB2 2.2.31).
func control(session, name string, code uint32, data []byte) call {
	const (
		dataAt = smb2HeaderLen + 56
		room   = 1 << 16
		aFSCTL = 1
	)

	return call{
		session: session, cmd: cmdIoctl, tree: files, file: name,
		body: encode([2]uint16{57, 0}, code),
		after: encode([2]uint32{dataAt, uint32(len(data))}, uint32(0), [2]uint32{dataAt, 0}, uint32(room), //nolint:gosec // short
			[2]uint32{aFSCTL, 0}, data),
	}
}

// failures is the script of the errors no other script gets.
func failures() script {
	const (
		full, child, kept, small, held = "full", `full\child`, "kept", "small", "held"

		onlyRead = 0x1

		notEmpty     = "STATUS_DIRECTORY_NOT_EMPTY (0xc0000101)"
		cannotDelete = "STATUS_CANNOT_DELETE (0xc0000121)"
		diskFull     = "STATUS_DISK_FULL (0xc000007f)"
		inUse        = "STATUS_DUPLICATE_OBJECTID (0xc000022a)"
		fault        = "STATUS_INTERNAL_ERROR (0xc00000e5)"
	)

	set := func(name string, class uint8, data ...any) call {
		return setInfo("alice", name, aboutFile, class, 0, encode(data...))
	}

	steps := enter(0, "alice")
	add := func(ss ...send) { steps = append(steps, on(0, ss...)...) }

	add(once("a directory", success, file{name: full, how: createIt, options: aDirectory}.by("alice"))...)
	add(once("a file in it", success, file{name: child, how: createIt}.by("alice"))...)
	add(
		ask("an open of the directory", success, file{name: full, how: openIt, options: aDirectory}.by("alice")),
		ask("a disposition to delete a directory with a file", notEmpty, set(full, disposition, uint8(1))),
		ask("the directory's CLOSE", success, shut("alice", full)),

		ask("a file to keep", success, file{name: kept, how: createIt}.by("alice")),
		ask("the attribute that keeps it", success, set(kept, basicInfo, [4]uint64{}, [2]uint32{onlyRead, 0})),
		ask("a disposition to delete it", cannotDelete, set(kept, disposition, uint8(1))))
	add(once("an open that deletes it", cannotDelete, file{name: kept, how: openIt, access: toDelete, options: deleteOnClose}.by("alice"))...)
	add(once("an open to write to it", denied, file{name: kept, how: openIt, access: toWrite}.by("alice"))...)
	add(
		ask("the CLOSE of the file kept", success, shut("alice", kept)),

		ask("a small file", success, file{name: small, how: createIt}.by("alice")),
		// The disk below Samba holds no attribute larger than a block, which it tells as a full disk.
		ask("an attribute too large", diskFull, set(small, eaInfo, uint32(0), [2]uint8{0, 4}, uint16(60000), []byte("WIRE\x00"+strings.Repeat("x", 60000)))),
		ask("an allocation larger than the volume", success, set(small, allocationInfo, uint64(1<<60))),
		ask("an end past the last offset", invalid, set(small, endOfFileInfo, uint64(1<<63))),
		ask("the CLOSE of the small file", success, shut("alice", small)))

	guid := tag{"DH2Q", encode(uint32(0), uint32(0), uint64(0), [16]byte{0: 7, 15: 0xfd})}
	add(
		ask("a durable open", success, file{name: held, how: openOrMake, oplock: batch, tags: []tag{guid}}.by("alice")))
	add(once("another with its CreateGuid", inUse, file{name: held, how: openOrMake, oplock: batch, tags: []tag{guid}}.by("alice"))...)
	add(ask("the durable open's CLOSE", success, shut("alice", held)))

	there := file{name: "new", how: createIt}.by("alice")
	there.tree = readOnly
	add(ask("a share to read", success, connect("alice", readOnly)))
	add(once("a new file in a share to read", denied, there)...)

	add(together(
		link{"a chain that opens nothing, first request", success, connect("alice", files)},
		link{"a chain that opens nothing, second request", fileClosed, shut("alice", previous)})...)

	// What would wait has to be the last of its chain, or a CREATE.
	early := watchFor("alice", previous, 1, false, 4096)
	early.waits = false
	add(together(
		link{"a directory to watch in a chain", success, file{name: full, how: openIt, options: aDirectory}.by("alice")},
		link{"a watch with a request after it", cancelled, early},
		link{"the CLOSE after that watch", success, shut("alice", previous)})...)

	pipe := file{name: "srvsvc", how: openIt}.by("alice")
	pipe.tree = pipes
	waiting := readAt("alice", previous, 0, 1024, 0)
	waiting.tree = pipes
	end := shut("alice", previous)
	end.tree = pipes
	add(ask("the share of pipes", success, connect("alice", pipes)))
	add(together(
		link{"a pipe", success, pipe},
		link{"a READ of nothing with a request after it", fault, waiting},
		link{"the CLOSE after that READ", success, end})...)

	return script{"errors", []string{child, full + `\`, kept, small, held}, steps}
}

// refused is the script of what the server does not do.
func refused() script {
	const name = "refused"

	const (
		notDFS   = "STATUS_FS_DRIVER_REQUIRED (0xc000019c)"
		noCode   = "STATUS_INVALID_DEVICE_REQUEST (0xc0000010)"
		notALink = "STATUS_NOT_A_REPARSE_POINT (0xc0000275)"
		noHandle = "STATUS_INVALID_HANDLE (0xc0000008)"
	)

	steps := enter(0, "alice")
	add := func(ss ...send) { steps = append(steps, on(0, ss...)...) }

	add(ask("a file", success, file{name: name, how: createIt}.by("alice")))

	path := encode(utf16.Encode([]rune(`\wire\wire` + "\x00")))
	pathLen := uint16(len(path)) //nolint:gosec // a short name

	for _, c := range []struct {
		name   string
		code   uint32
		on     string
		data   []byte
		answer string
	}{
		{"a DFS referral", 0x00060194, previous, encode(uint16(4), path), notDFS},
		{"an extended DFS referral", 0x000601b0, previous, encode([2]uint16{4, 0}, uint32(2+pathLen), pathLen, path), noCode},
		{"an offloaded read", 0x00094264, name, make([]byte, 32), noCode},
		{"an offloaded write", 0x00098268, name, make([]byte, 544), noCode},
		{"resiliency", 0x001401d4, name, encode([2]uint32{1000, 0}), noCode},
		{"compression", 0x0009c040, name, encode(uint16(1)), notSupported},
		{"a trim", 0x00098208, name, encode([4]uint32{0, 0, 1}, [2]uint64{0, 4096}), noCode},
		{"the integrity asked", 0x0009027c, name, nil, noCode},
		{"the integrity set", 0x0009c280, name, encode([2]uint16{2, 0}, uint32(0)), noCode},
		{"support for a shared virtual disk", 0x00090300, name, nil, noCode},
		{"a tunnel to a shared virtual disk", 0x00090304, name, make([]byte, 16), noCode},
		{"an object ID set", 0x00090098, name, make([]byte, 64), noCode},
		{"an object ID deleted", 0x000900a0, name, nil, noCode},
		{"a reparse point set", 0x000900a4, name, encode(uint32(0xa000000c), [2]uint16{12, 0}, [4]uint16{}, uint32(1)), notALink},
		{"a reparse point deleted", 0x000900ac, name, encode(uint32(0xa000000c), [2]uint16{}), notALink},
		{"a control code that does not exist", 0x0009fffc, name, nil, noCode},
	} {
		add(ask(c.name, c.answer, control("alice", c.on, c.code, c.data)))
	}

	const (
		alternateName, shortName, validLength = 21, 40, 39

		volumeLabel, volumeObjectID = 2, 8

		itsLabel = 0x10
	)

	other := call{session: "alice", cmd: 0xff, tree: files, body: empty}

	add(
		ask("the alternate name", success, infoOf("alice", name, aboutFile, alternateName, 0, 4096)),
		ask("a short name set", notSupported, setInfo("alice", name, aboutFile, shortName, 0, encode(uint32(6), utf16.Encode([]rune("a.b"))))),
		ask("a valid length set", notSupported, setInfo("alice", name, aboutFile, validLength, 0, encode(uint64(0)))),
		ask("a volume's label set", noClass, setInfo("alice", name, aboutVolume, volumeLabel, 0, encode(uint32(8), utf16.Encode([]rune("wire"))))),
		ask("a volume's object ID set", noClass, setInfo("alice", name, aboutVolume, volumeObjectID, 0, make([]byte, 64))),
		ask("the mandatory label", success, infoOf("alice", name, aboutDescriptor, 0, itsLabel, 4096)),
		ask("a mandatory label set", success, setInfo("alice", name, aboutDescriptor, 0, itsLabel, encode([2]uint8{1, 0}, uint16(0x8000), [4]uint32{}))),
		ask("quotas", noHandle, infoOf("alice", name, 4, 0, 0, 4096)),
		ask("a class that does not exist", noClass, infoOf("alice", name, aboutFile, 0xfe, 0, 4096)),
		ask("a volume's class that does not exist", noClass, infoOf("alice", name, aboutVolume, 0xfe, 0, 4096)),
		ask("a kind of information that does not exist", invalid, infoOf("alice", name, 9, 0, 0, 4096)),
		ask("a class set that does not exist", noClass, setInfo("alice", name, aboutFile, 0xfe, 0, make([]byte, 8))),
		ask("the CLOSE", success, shut("alice", name)),
		ask("a command that does not exist", invalid, other),
	)

	return script{"refused", []string{name}, steps}
}

// unprovoked are the statuses of the error table that no script gets: why no client has Samba
// answer one, and the test of DittoFS's answer, by its package's directory and its name.
var unprovoked = []struct{ status, why, dir, test string }{
	{"STATUS_DISK_QUOTA_EXCEEDED", "the share has no quotas, and Samba has another status for them", errorsDir, everyError},
	{"STATUS_EA_TOO_LARGE", "Samba leaves the limit to the disk below it, and says that is full", errorsDir, everyError},
	{"STATUS_FILE_NOT_AVAILABLE", "Samba has no grace period and moves no share", errorsDir, everyError},
	{"STATUS_INSUFFICIENT_RESOURCES", "it takes more than 511 requests that wait", "internal/adapter/smb", "TestAConnectionPutsOff511Requests"},
	{"STATUS_MEDIA_WRITE_PROTECTED", "Samba denies access to write to a share to read", errorsDir, everyError},
	{"STATUS_NETWORK_SESSION_EXPIRED", "it takes a ticket that expires", "internal/adapter/smb", "TestAnExpiredSession"},
	{"STATUS_NONE_MAPPED", "Samba keeps a SID it has no account for", errorsDir, everyError},
	{"STATUS_NOT_SAME_DEVICE", "a share of Samba's is one filesystem here", errorsDir, everyError},
	{"STATUS_UNEXPECTED_IO_ERROR", "it takes a disk that fails, and Samba has another status for that", errorsDir, everyError},
}

const (
	errorsDir  = "internal/adapter/smb/ops"
	everyError = "TestEachErrorIsAnsweredItsStatus"
)

// Every status of the error table is one that a script gets from Samba, or has a row in unprovoked
// with the reason and a test that is there. Catches a new error whose status nobody compared with
// Samba, a row whose test was removed, and a row that a script has made untrue.
func TestEveryStatus(t *testing.T) {
	const root = "../../"

	table, err := os.ReadFile(root + errorsDir + "/testdata/errors.golden")
	if err != nil {
		t.Fatal(err)
	}

	compared := map[string]bool{}

	for _, s := range catalogue {
		for _, p := range s.steps {
			status, _, _ := strings.Cut(p.answer, " ")
			compared[status] = true
		}
	}

	left := map[string]bool{}

	for line := range strings.Lines(string(table)) {
		if status, _, _ := strings.Cut(line, " "); strings.HasPrefix(status, "STATUS_") && !compared[status] {
			left[status] = true
		}
	}

	for _, u := range unprovoked {
		if !left[u.status] {
			t.Errorf("%s has a row, and a script gets it or the error table has it no more, or it has two", u.status)
		}

		delete(left, u.status)

		if u.why == "" {
			t.Errorf("%s has no reason", u.status)
		}

		tests, err := filepath.Glob(root + u.dir + "/*_test.go")
		if err != nil {
			t.Fatal(err)
		}

		if !slices.ContainsFunc(tests, func(name string) bool {
			text, err := os.ReadFile(name)
			return err == nil && strings.Contains(string(text), "\nfunc "+u.test+"(t *testing.T)")
		}) {
			t.Errorf("%s: %s has no test %s", u.status, u.dir, u.test)
		}
	}

	for status := range left {
		t.Errorf("no script gets %s from Samba, and it has no row in unprovoked", status)
	}
}
