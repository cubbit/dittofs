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
		{name: "a journal added on the path's device", path: "/s", journals: map[string]pathID{"/j": {device: 2}, "/k": {device: 1}}, order: []string{"/j", "/k"}, want: "with journal /k"},
		{name: "a journal that cannot be checked", path: "/s", journals: map[string]pathID{"/j": {device: 2, unknown: "on Spaces"}}, order: []string{"/j"}, want: "journal /j: on Spaces"},
		{name: "a journal that cannot be identified", path: "/s", journals: map[string]pathID{}, order: []string{"/j"}, want: "journal /j: no identity for /j"},
		{name: "a path that cannot be checked", path: "/u", journals: map[string]pathID{"/u": {device: 3, unknown: "unsupported"}}, want: "salvage.path /u refused: unsupported"},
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
// btrfs subvolumes of one filesystem, two ZFS datasets of one pool, two thin
// volumes of one pool, two LVs on separate disks, and a mount point with an
// escaped space. Each path has a device of its own, so only the mount source
// or the block devices can refuse it.
func TestLinuxPathID(t *testing.T) {
	root := os.DirFS(filepath.Join("testdata", "salvagepath", "host"))
	var devs = map[string]uint64{}
	id := func(p string) (pathID, error) {
		if _, ok := devs[p]; !ok {
			devs[p] = uint64(len(devs) + 1)
		}
		return linuxPathID(root, p, devs[p])
	}
	for _, tc := range []struct {
		name, salvage, journal, want string
	}{
		{name: "btrfs subvolumes", salvage: "/srv/btrfs/salvage/x", journal: "/srv/btrfs/journal", want: "btrfs filesystem /dev/sdb"},
		{name: "ZFS datasets", salvage: "/srv/zfs/salvage", journal: "/srv/zfs/journal/j", want: "ZFS pool tank"},
		{name: "thin volumes", salvage: "/srv/thin/salvage", journal: "/srv/thin/journal", want: "block device sda2"},
		{name: "LVs on separate disks", salvage: "/srv/lv/salvage", journal: "/srv/lv/journal"},
		{name: "an escaped mount point", salvage: "/srv/with space/s", journal: "/var/journal"},
		{name: "the root filesystem", salvage: "/var/salvage", journal: "/var/journal", want: "block device sda1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSalvagePath(tc.salvage, []string{tc.journal}, id)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("salvage %s, journal %s: %v, want taken", tc.salvage, tc.journal, err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("salvage %s, journal %s: %v, want a refusal sharing %q", tc.salvage, tc.journal, err, tc.want)
			}
		})
	}
}

// TestSalvagePathIDHost runs this host's reader over a temporary directory and
// a journal directory beneath it, which lie on one device.
func TestSalvagePathIDHost(t *testing.T) {
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
	default:
		t.Skipf("no salvage path reader on %s", runtime.GOOS)
	}
	dir := t.TempDir()
	journal := filepath.Join(dir, "journal")
	if err := os.Mkdir(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	err := checkSalvagePath(dir, []string{journal}, salvagePathID)
	if err == nil || !strings.Contains(err.Error(), "with journal "+journal) {
		t.Fatalf("salvage %s over journal %s: %v, want a refusal naming the journal", dir, journal, err)
	}
}

// TestDarwinPathID compares mount sources statfs reports: two volumes of one
// APFS container share its free space, volumes of two do not.
func TestDarwinPathID(t *testing.T) {
	for _, tc := range []struct {
		name, salvage, journal, want string
	}{
		{name: "one container", salvage: "/dev/disk3s5", journal: "/dev/disk3s1s1", want: "container disk3"},
		{name: "two containers", salvage: "/dev/disk5s1", journal: "/dev/disk3s5"},
		{name: "not a disk", salvage: "map auto_home", journal: "/dev/disk3s5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := map[string]pathID{"/s": darwinPathID(1, tc.salvage), "/j": darwinPathID(2, tc.journal)}
			err := checkSalvagePath("/s", []string{"/j"}, idsOf(ids))
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("salvage on %s, journal on %s: %v, want taken", tc.salvage, tc.journal, err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("salvage on %s, journal on %s: %v, want a refusal sharing %q", tc.salvage, tc.journal, err, tc.want)
			}
		})
	}
}

// Recorded Windows answers: VOLUME_DISK_EXTENTS with one extent, and a
// STORAGE_DEVICE_DESCRIPTOR whose BusType is NVMe (0x11) or Spaces (0x10).
const (
	extentsDisk0 = "01000000" + "00000000" + "00000000" + "00000000" + "0000100000000000" + "00000000e8000000"
	extentsDisk1 = "01000000" + "00000000" + "01000000" + "00000000" + "0000100000000000" + "00000000e8000000"
	descNVMe     = "01000000" + "40000000" + "00000000" + "28000000" + "30000000" + "38000000" + "00000000" + "11000000" + "0000000000000000"
	descSpaces   = "01000000" + "40000000" + "00000000" + "28000000" + "30000000" + "38000000" + "00000000" + "10000000" + "0000000000000000"
)

func TestWindowsPathID(t *testing.T) {
	type vol struct {
		serial  uint32
		extents string
		desc    string
	}
	for _, tc := range []struct {
		name             string
		salvage, journal vol
		want             string
	}{
		{name: "own volume and disk", salvage: vol{1, extentsDisk1, descNVMe}, journal: vol{2, extentsDisk0, descNVMe}},
		{name: "one volume", salvage: vol{2, extentsDisk1, descNVMe}, journal: vol{2, extentsDisk0, descNVMe}, want: "device 0x2"},
		{name: "one disk", salvage: vol{1, extentsDisk0, descNVMe}, journal: vol{2, extentsDisk0, descNVMe}, want: "block device PhysicalDrive0"},
		{name: "a Storage Spaces path", salvage: vol{1, extentsDisk1, descSpaces}, journal: vol{2, extentsDisk0, descNVMe}, want: "Storage Spaces"},
		{name: "a Storage Spaces journal", salvage: vol{1, extentsDisk1, descNVMe}, journal: vol{2, extentsDisk0, descSpaces}, want: "Storage Spaces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := map[string]pathID{}
			for p, v := range map[string]vol{"/s": tc.salvage, "/j": tc.journal} {
				ext, desc := mustHex(t, v.extents), mustHex(t, v.desc)
				id, err := windowsPathID(v.serial, ext, func(uint32) ([]byte, error) { return desc, nil })
				if err != nil {
					t.Fatalf("windowsPathID(%s): %v", p, err)
				}
				ids[p] = id
			}
			err := checkSalvagePath("/s", []string{"/j"}, idsOf(ids))
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("checkSalvagePath: %v, want taken", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("checkSalvagePath: %v, want a refusal containing %q", err, tc.want)
			}
		})
	}
}

func TestWindowsPathIDShort(t *testing.T) {
	ext := mustHex(t, extentsDisk0)
	desc := mustHex(t, descNVMe)
	for _, tc := range []struct {
		name      string
		ext, desc []byte
	}{
		{name: "no header", ext: ext[:4], desc: desc},
		{name: "an extent cut short", ext: ext[:len(ext)-1], desc: desc},
		{name: "a descriptor without its bus type", ext: ext, desc: desc[:30]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := windowsPathID(1, tc.ext, func(uint32) ([]byte, error) { return tc.desc, nil })
			if err == nil {
				t.Fatalf("windowsPathID over %d extent and %d descriptor bytes = nil, want an error", len(tc.ext), len(tc.desc))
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
