package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// errSalvageUnset refuses an export when the bootstrap sets no salvage.path.
var errSalvageUnset = errors.New("engine: salvage.path is unset")

// salvageShared is a refusal of a salvage.path that shares a device, a
// filesystem or free space with a journal.
type salvageShared struct{ error }

// pathID is what a directory shares with another: its device, what shares its
// free space by name, and the block devices beneath it. Two directories that
// agree on any element share a device, a filesystem or free space (RFC 13
// §2.2). salvagePathID reads one on this host.
//
// decision: salvagePathID has a reader on Linux, macOS and Windows only, the
// journal's platforms (RFC 28 Appendix A); like the journal, the engine does
// not build elsewhere. A platform that joins the appendix adds its reader.
type pathID struct {
	device uint64   // the stat device; the volume serial on Windows
	pool   string   // a btrfs filesystem, a ZFS pool, an APFS container
	leaves []string // the block devices or disks it lies on
}

// checkSalvagePath refuses path when it shares a device, a filesystem or free
// space with any of journals, naming the journal and what they share, or
// when it or a journal cannot be identified (RFC 1 §3, RFC 13 §2.2). Each
// journal is compared with the path, so a journal added since the last start
// is checked against it. An unset path is refused as errSalvageUnset.
//
// ponytail: the check and its readers are the engine's, salvage.path's only
// reader today, though RFC 13 §2.2 holds backups.spill_path and events.path
// to the same rule, and the mountinfo parse repeats the journal's internal
// one. Move both into one package the three paths' owners share when a
// second scratch path gets its reader.
func checkSalvagePath(path string, journals []string, id func(string) (pathID, error)) error {
	if path == "" {
		return errSalvageUnset
	}
	// A link followed by "..", cleaned away before the check resolves the
	// link, would have the check and the export reach different directories.
	if slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
		return fmt.Errorf("engine: salvage.path %s refused: it holds a \"..\" element", path)
	}
	p, err := id(path)
	if err != nil {
		return fmt.Errorf("engine: salvage.path %s refused: %w", path, err)
	}
	for _, dir := range journals {
		j, err := id(dir)
		if err != nil {
			return fmt.Errorf("engine: salvage.path %s refused: journal %s: %w", path, dir, err)
		}
		if what := shared(p, j); what != "" {
			return salvageShared{fmt.Errorf("engine: salvage.path %s refused: it shares %s with journal %s", path, what, dir)}
		}
	}
	return nil
}

// shared names the first element a and b share, or "" when none.
func shared(a, b pathID) string {
	if a.device == b.device {
		return fmt.Sprintf("device %#x", a.device)
	}
	if a.pool != "" && a.pool == b.pool {
		return a.pool
	}
	for _, l := range a.leaves {
		if slices.Contains(b.leaves, l) {
			return "block device " + l
		}
	}
	return ""
}

// existingPath is p absolute with its links resolved, or, while p does not
// exist, its nearest ancestor that does: salvage.path may not exist yet, and
// the export creates it on its ancestor's filesystem. Any other error, such
// as a permission refused, a link loop or a dangling link, is returned,
// never walked past.
func existingPath(p string) (string, error) {
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	for {
		real, err := filepath.EvalSymlinks(p)
		if !errors.Is(err, fs.ErrNotExist) {
			return real, err
		}
		// A name that exists but does not resolve, a dangling link, is
		// refused: its target's filesystem is not its parent's.
		if _, lerr := os.Lstat(p); !errors.Is(lerr, fs.ErrNotExist) {
			return "", err
		}
		up := filepath.Dir(p)
		if up == p {
			return "", err
		}
		p = up
	}
}

// apfsDisk matches the whole disk of a macOS mount source: every volume
// diskNsM of an APFS container diskN shares its free space.
var apfsDisk = regexp.MustCompile(`^/dev/(disk[0-9]+)s[0-9]+`)

// darwinPathID is a macOS directory's identity from its stat device and the
// mount source statfs reports. Two partitions of one disk that is no APFS
// container are refused too, which is stricter than RFC 13 §2.2 and safe.
//
// ponytail: a volume of a disk image reads as its own disk, though the
// image's file may lie on a journal's volume. Refuse an image-backed disk
// once a macOS node is found salvaging onto one.
//
// A source that is no disk slice (a network, FUSE or autofs mount) is refused
// as unknown, as on Linux, since its free space may be a journal's.
func darwinPathID(device uint64, source string) (pathID, error) {
	m := apfsDisk.FindStringSubmatch(source)
	if m == nil {
		return pathID{}, fmt.Errorf("mount source %s is no disk, whose free space cannot be checked", source)
	}
	return pathID{device: device, pool: "container " + m[1]}, nil
}

// The Windows structures the volume's disks are read from (winioctl.h).
const (
	dword = 4 // a DWORD's width
	qword = 8 // a LARGE_INTEGER's width, and a DWORD padded to it
	// VOLUME_DISK_EXTENTS: NumberOfDiskExtents, padded to the alignment of the
	// DISK_EXTENT array that follows.
	diskExtentsHeader = qword
	// DISK_EXTENT: DiskNumber padded, StartingOffset, ExtentLength.
	diskExtentSize = 3 * qword
	// STORAGE_DEVICE_DESCRIPTOR's DeviceType, DeviceTypeModifier,
	// RemovableMedia and CommandQueueing, one byte each.
	descriptorFlags = 4
	// STORAGE_DEVICE_DESCRIPTOR's BusType follows Version, Size, the flags and
	// four DWORD offsets.
	busTypeOffset            = dword + dword + descriptorFlags + 4*dword
	busTypeSpaces            = 0x10 // STORAGE_BUS_TYPE's BusTypeSpaces
	busTypeFileBackedVirtual = 0x0f // STORAGE_BUS_TYPE's BusTypeFileBackedVirtual
)

// windowsPathID is a Windows directory's identity from its volume serial, the
// VOLUME_DISK_EXTENTS its volume answers, and each disk's
// STORAGE_DEVICE_DESCRIPTOR, which descriptor reads. Two volumes of one disk
// are refused, which is stricter than RFC 13 §2.2 and safe.
//
// decision: a volume on a Storage Spaces disk cannot be checked, since two
// thin spaces of one pool name different disks yet share the pool's free
// space, nor can one on a file-backed virtual disk, whose file may lie on a
// journal's volume; each is refused, which is stricter than RFC 13 §2.2 and
// safe. Withdraw it if a Windows node must salvage onto Storage Spaces.
func windowsPathID(serial uint32, extents []byte, descriptor func(disk uint32) ([]byte, error)) (pathID, error) {
	if len(extents) < diskExtentsHeader {
		return pathID{}, fmt.Errorf("volume disk extents: %d bytes", len(extents))
	}
	n := binary.LittleEndian.Uint32(extents)
	if n == 0 {
		return pathID{}, errors.New("volume reports no disk extents, so its free space cannot be checked")
	}
	if uint64(len(extents)) < diskExtentsHeader+uint64(n)*diskExtentSize {
		return pathID{}, fmt.Errorf("volume disk extents: %d bytes for %d extents", len(extents), n)
	}
	id := pathID{device: uint64(serial)}
	for i := range n {
		disk := binary.LittleEndian.Uint32(extents[diskExtentsHeader+i*diskExtentSize:])
		d, err := descriptor(disk)
		if err != nil {
			return pathID{}, fmt.Errorf("disk %d: %w", disk, err)
		}
		if len(d) < busTypeOffset+dword {
			return pathID{}, fmt.Errorf("disk %d: storage device descriptor: %d bytes", disk, len(d))
		}
		switch binary.LittleEndian.Uint32(d[busTypeOffset:]) {
		case busTypeSpaces:
			return pathID{}, fmt.Errorf("disk %d is a Storage Spaces disk, whose pool's free space cannot be checked", disk)
		case busTypeFileBackedVirtual:
			return pathID{}, fmt.Errorf("disk %d is a file-backed virtual disk, whose file's free space cannot be checked", disk)
		}
		id.leaves = append(id.leaves, fmt.Sprintf("PhysicalDrive%d", disk))
	}
	return id, nil
}
