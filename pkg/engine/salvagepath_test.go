package engine

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// idsOf answers each path's identity from a table, and an error for one it
// does not hold.
func idsOf(ids map[string]pathID) func(string) (pathID, error) {
	return func(p string) (pathID, error) {
		id, ok := ids[p]
		if !ok {
			return pathID{}, fmt.Errorf("no identity for %s", p)
		}
		return id, nil
	}
}

func TestCheckSalvagePath(t *testing.T) {
	salvage := pathID{device: 1, pool: "ZFS pool scratch", leaves: []string{"sdz"}}
	for _, tc := range []struct {
		name     string
		path     string
		journals map[string]pathID
		order    []string
		want     string // a substring of the refusal; "" when the path is taken
	}{
		{name: "own device", path: "/s", journals: map[string]pathID{"/j": {device: 2, pool: "ZFS pool tank", leaves: []string{"sda"}}}, order: []string{"/j"}},
		{name: "device", path: "/s", journals: map[string]pathID{"/j": {device: 1}}, order: []string{"/j"}, want: "shares device 0x1 with journal /j"},
		{name: "pool", path: "/s", journals: map[string]pathID{"/j": {device: 2, pool: "ZFS pool scratch"}}, order: []string{"/j"}, want: "shares ZFS pool scratch with journal /j"},
		{name: "leaf", path: "/s", journals: map[string]pathID{"/j": {device: 2, leaves: []string{"sdy", "sdz"}}}, order: []string{"/j"}, want: "shares block device sdz with journal /j"},
		{name: "a journal added on the path's device", path: "/s", journals: map[string]pathID{"/j": {device: 2}, "/k": {device: 1}}, order: []string{"/j", "/k"}, want: "shares device 0x1 with journal /k"},
		{name: "a journal that cannot be identified", path: "/s", journals: map[string]pathID{}, order: []string{"/j"}, want: "journal /j: no identity for /j"},
		{name: "a path through ..", path: "/s/../s", journals: map[string]pathID{"/j": {device: 2}}, order: []string{"/j"}, want: `holds a ".." element`},
		{name: "a path that cannot be identified", path: "/u", journals: map[string]pathID{"/j": {device: 2}}, order: []string{"/j"}, want: "salvage.path /u refused: no identity for /u"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := map[string]pathID{"/s": salvage}
			for p, id := range tc.journals {
				ids[p] = id
			}
			err := checkSalvagePath(tc.path, tc.order, idsOf(ids))
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("checkSalvagePath(%s, %v) = %v, want nil", tc.path, tc.order, err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("checkSalvagePath(%s, %v) = %v, want a refusal containing %q", tc.path, tc.order, err, tc.want)
			}
		})
	}
}

func TestCheckSalvagePathUnset(t *testing.T) {
	err := checkSalvagePath("", []string{"/j"}, idsOf(nil))
	if !errors.Is(err, errSalvageUnset) {
		t.Fatalf("checkSalvagePath of an unset path = %v, want errSalvageUnset", err)
	}
}

// TestLinuxPathID reads a recorded host's mount table and sys/block: two
// btrfs subvolumes of one filesystem, mounted through one member, two or a
// device-mapper member, beside two btrfs filesystems apart and a member no
// filesystem lists, two ZFS datasets of one pool, two thin volumes of one pool, two LVs on separate
// disks, a mount point with an escaped space, a mount hidden by a later one at
// its parent, a loop device, a ZFS volume, and a device no mount line names.
// Each path has a device of its own, so only the mount source or the block
// devices can refuse it.
func TestLinuxPathID(t *testing.T) {
	root := os.DirFS(filepath.Join("testdata", "salvagepath", "host"))
	// A btrfs subvolume's device is anonymous, none of its mount's.
	journals := map[string]string{
		"/var/journal": "8:1", "/srv/btrfs/journal": "0:44", "/srv/zfs/journal/j": "0:50", "/srv/thin/journal": "253:3",
		"/srv/lv/journal": "253:5", "/srv/lv/salvage": "253:6", "/srv/md/journal": "259:1",
	}
	for _, tc := range []struct {
		name, salvage, majMin, journal, want string
	}{
		{name: "btrfs subvolumes", salvage: "/srv/btrfs/salvage/x", majMin: "0:47", journal: "/srv/btrfs/journal", want: "btrfs filesystem 4f1c2a7e-9b3d-4e5f-8a6b-1c2d3e4f5a6b"},
		{name: "btrfs on a device-mapper member", salvage: "/srv/btrfs3/salvage", majMin: "0:53", journal: "/srv/btrfs/journal", want: "btrfs filesystem 4f1c2a7e-9b3d-4e5f-8a6b-1c2d3e4f5a6b"},
		{name: "btrfs filesystems apart", salvage: "/srv/btrfs4/salvage", majMin: "0:55", journal: "/srv/btrfs/journal"},
		{name: "a btrfs member no filesystem lists", salvage: "/srv/btrfs5/salvage", majMin: "0:57", journal: "/var/journal", want: "btrfs device sdj is in no filesystem"},
		{name: "btrfs subvolumes mounted through two members", salvage: "/srv/btrfs2/salvage", majMin: "0:49", journal: "/srv/btrfs/journal", want: "btrfs filesystem 4f1c2a7e-9b3d-4e5f-8a6b-1c2d3e4f5a6b"},
		{name: "ZFS datasets", salvage: "/srv/zfs/salvage", majMin: "0:51", journal: "/srv/zfs/journal/j", want: "ZFS pool tank"},
		{name: "thin volumes", salvage: "/srv/thin/salvage", majMin: "253:4", journal: "/srv/thin/journal", want: "shares block device sda2"},
		{name: "LVs on separate disks", salvage: "/srv/lv/salvage", majMin: "253:6", journal: "/srv/lv/journal"},
		{name: "the root filesystem", salvage: "/var/salvage", majMin: "8:1", journal: "/var/journal", want: "shares block device sda1"},
		{name: "a mount hidden at its parent", salvage: "/srv/hidden/x", majMin: "259:5", journal: "/srv/lv/salvage", want: "shares block device nvme0n1"},
		{name: "an escaped mount point on no block device", salvage: "/srv/with space/s", majMin: "0:60", journal: "/var/journal", want: "/srv/with space is a tmpfs mount on no block device"},
		{name: "a loop device", salvage: "/srv/loop", majMin: "7:0", journal: "/var/journal", want: "block device loop0 is no disk"},
		{name: "a partitioned RAID array's partitions", salvage: "/srv/md/salvage", majMin: "259:2", journal: "/srv/md/journal", want: "shares block device sde1 with"},
		{name: "a loop device's partition", salvage: "/srv/looppart", majMin: "259:0", journal: "/var/journal", want: "block device loop0p1 is no disk"},
		{name: "a ZFS volume", salvage: "/srv/zvol", majMin: "230:0", journal: "/var/journal", want: "block device zd0 is no disk"},
		{name: "a device no mount line names", salvage: "/srv/thin/salvage", majMin: "253:9", journal: "/var/journal", want: "no mount holds /srv/thin/salvage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The salvage path's device is 1 and each journal's its own.
			id := func(p string) (pathID, error) {
				if p == tc.salvage {
					return linuxPathID(root, p, 1, tc.majMin)
				}
				return linuxPathID(root, p, 2, journals[p])
			}
			err := checkSalvagePath(tc.salvage, []string{tc.journal}, id)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("salvage %s, journal %s: %v, want taken", tc.salvage, tc.journal, err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("salvage %s, journal %s: %v, want a refusal containing %q", tc.salvage, tc.journal, err, tc.want)
			}
		})
	}
}

func TestMountOfRefusesAMalformedTable(t *testing.T) {
	for _, tc := range []struct{ name, table, want string }{
		{name: "no separator", table: "22 1 8:1 / / rw shared:1 ext4 /dev/sda1 rw\n", want: "malformed line"},
		{name: "a bad escape", table: "22 1 8:1 / /a\\09 rw - ext4 /dev/sda1 rw\n", want: "malformed mount point"},
		{name: "a bad escape in the source", table: "22 1 8:1 / /b rw - ext4 /dev/x\\9 rw\n", want: "malformed source"},
		{name: "no mount holds the path", table: "22 1 8:1 / /a rw - ext4 /dev/sda1 rw\n", want: "no mount holds /b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := mountOf(tc.table, "/b", "8:1")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("mountOf(%q) = %v, want an error containing %q", tc.table, err, tc.want)
			}
		})
	}
}

// TestSalvagePathIDHost runs this host's reader over the test's working
// directory and a salvage path not yet made under its testdata, which lie on
// one device: the two are identified and share it. It uses the working
// directory, not a temporary one, which may lie on tmpfs, overlay or a loop
// device that the check refuses as unknown; with the CI variable set it must
// be checkable, and without it a working directory that is not skips.
func TestSalvagePathIDHost(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// Not made, so it resolves to testdata, a directory other than wd.
	salvage := filepath.Join(wd, "testdata", "salvage", "not", "made")
	err = checkSalvagePath(salvage, []string{wd}, salvagePathID)
	if os.Getenv("CI") == "" && err != nil && strings.Contains(err.Error(), "cannot be checked") {
		t.Skipf("the working directory cannot be checked on this host: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "with journal "+wd) {
		t.Fatalf("salvage %s over journal %s: %v, want a refusal naming the journal", salvage, wd, err)
	}
}

// TestDarwinPathID compares mount sources statfs reports: two volumes of one
// APFS container share its free space, volumes of two do not, and a source
// that is no disk is refused on either side.
func TestDarwinPathID(t *testing.T) {
	for _, tc := range []struct {
		name, salvage, journal, want string
	}{
		{name: "one container", salvage: "/dev/disk3s5", journal: "/dev/disk3s1s1", want: "container disk3"},
		{name: "two containers", salvage: "/dev/disk5s1", journal: "/dev/disk3s5"},
		{name: "not a disk", salvage: "map auto_home", journal: "/dev/disk3s5", want: "mount source map auto_home is no disk"},
		{name: "a journal on no disk", salvage: "/dev/disk3s5", journal: "//user@server/share", want: "journal /j: mount source //user@server/share is no disk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources := map[string]string{"/s": tc.salvage, "/j": tc.journal}
			devices := map[string]uint64{"/s": 1, "/j": 2}
			err := checkSalvagePath("/s", []string{"/j"}, func(p string) (pathID, error) { return darwinPathID(devices[p], sources[p]) })
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("salvage on %s, journal on %s: %v, want taken", tc.salvage, tc.journal, err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("salvage on %s, journal on %s: %v, want a refusal containing %q", tc.salvage, tc.journal, err, tc.want)
			}
		})
	}
}

// Hand-built Windows answers: VOLUME_DISK_EXTENTS with one extent or two, and a
// STORAGE_DEVICE_DESCRIPTOR whose BusType is NVMe (0x11), Spaces (0x10) or
// FileBackedVirtual (0x0f).
const (
	extentsDisk0  = "01000000" + "00000000" + "00000000" + "00000000" + "0000100000000000" + "00000000e8000000"
	extentsDisk1  = "01000000" + "00000000" + "01000000" + "00000000" + "0000100000000000" + "00000000e8000000"
	extentsDisk2  = "01000000" + "00000000" + "02000000" + "00000000" + "0000100000000000" + "00000000e8000000"
	extentsDisks2 = "02000000" + "00000000" + "01000000" + "00000000" + "0000100000000000" + "00000000e8000000" + "02000000" + "00000000" + "0000100000000000" + "00000000e8000000"
	descHead      = "01000000" + "40000000" + "00000000" + "28000000" + "30000000" + "38000000" + "00000000"
	descTail      = "0000000000000000"
	descNVMe      = descHead + "11000000" + descTail
	descSpaces    = descHead + "10000000" + descTail
	descFileBased = descHead + "0f000000" + descTail
)

func TestWindowsPathID(t *testing.T) {
	type vol struct {
		serial  uint32
		extents string
	}
	for _, tc := range []struct {
		name             string
		salvage, journal vol
		want             string
	}{
		{name: "own volume and disk", salvage: vol{1, extentsDisk1}, journal: vol{2, extentsDisk0}},
		{name: "one volume", salvage: vol{2, extentsDisk1}, journal: vol{2, extentsDisk0}, want: "device 0x2"},
		{name: "one disk", salvage: vol{1, extentsDisk0}, journal: vol{2, extentsDisk0}, want: "block device PhysicalDrive0"},
		{name: "the second disk of a spanned volume", salvage: vol{1, extentsDisks2}, journal: vol{3, extentsDisk2}, want: "block device PhysicalDrive2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desc := mustHex(t, descNVMe)
			id := func(p string) (pathID, error) {
				v := map[string]vol{"/s": tc.salvage, "/j": tc.journal}[p]
				return windowsPathID(v.serial, mustHex(t, v.extents), func(uint32) ([]byte, error) { return desc, nil })
			}
			err := checkSalvagePath("/s", []string{"/j"}, id)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("checkSalvagePath: %v, want taken", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("checkSalvagePath: %v, want a refusal containing %q", err, tc.want)
			}
		})
	}
}

// TestWindowsPathIDRefuses refuses a disk it cannot check and an answer cut
// short.
func TestWindowsPathIDRefuses(t *testing.T) {
	ext := mustHex(t, extentsDisk0)
	desc := mustHex(t, descNVMe)
	for _, tc := range []struct {
		name, want string
		ext, desc  []byte
	}{
		{name: "a Storage Spaces disk", ext: ext, desc: mustHex(t, descSpaces), want: "disk 0 is a Storage Spaces disk"},
		{name: "a file-backed virtual disk", ext: ext, desc: mustHex(t, descFileBased), want: "disk 0 is a file-backed virtual disk"},
		{name: "no header", ext: ext[:3], desc: desc, want: "volume disk extents: 3 bytes"},
		{name: "no disk extents", ext: make([]byte, diskExtentsHeader), desc: desc, want: "volume reports no disk extents"},
		{name: "a disk that does not answer", ext: ext, desc: nil, want: "disk 0: no answer"},
		{name: "an extent cut short", ext: ext[:len(ext)-1], desc: desc, want: "for 1 extents"},
		{name: "a descriptor without its bus type", ext: ext, desc: desc[:30], want: "storage device descriptor: 30 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := windowsPathID(1, tc.ext, func(uint32) ([]byte, error) {
				if tc.desc == nil {
					return nil, errors.New("no answer")
				}
				return tc.desc, nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("windowsPathID over %d extent and %d descriptor bytes = %v, want an error containing %q", len(tc.ext), len(tc.desc), err, tc.want)
			}
		})
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestExistingPath resolves a path not yet made to its nearest ancestor, and
// returns an error it cannot see past rather than walking up over it.
func TestExistingPath(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := existingPath(filepath.Join(dir, "not", "made")); err != nil || got != dir {
		t.Fatalf("existingPath of a path not made under %s = %q, %v, want %q", dir, got, err, dir)
	}
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "gone"), dangling); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("no right to make a symbolic link: %v", err)
		}
		t.Fatal(err)
	}
	for _, p := range []string{dangling, filepath.Join(dangling, "salvage")} {
		if got, err := existingPath(p); err == nil {
			t.Fatalf("existingPath(%s) through a dangling link = %q, nil, want its error", p, got)
		}
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a directory's permissions refuse no lookup on windows or to root")
	}
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if got, err := existingPath(filepath.Join(locked, "salvage")); err == nil {
		t.Fatalf("existingPath under a directory refusing lookups = %q, nil, want its error", got)
	}
}
