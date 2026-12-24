package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"
)

// mountinfo's fields (proc(5), /proc/[pid]/mountinfo): the six fixed ones,
// optional ones ended by a lone "-", then the filesystem type and the source.
const (
	mountMajMin    = 2
	mountPoint     = 4
	mountFixed     = 6
	mountAfterSep  = 2 // the type and the source follow the separator
	sysBlock       = "sys/block"
	sysBtrfs       = "sys/fs/btrfs"
	procMountinfo  = "proc/self/mountinfo"
	mapperPrefix   = "/dev/mapper/"
	octalEscapeLen = 4 // a backslash and three octal digits
)

// diskPrefixes name the leaf block devices, and their partitions, taken as
// disks: SCSI, SATA and USB, NVMe, virtio, Xen, IDE and MMC. Any other leaf
// (a loop device, a ZFS volume, a network, Ceph or userspace block device)
// may take its space from a file or a pool its slaves do not show, so it is
// refused, which is stricter than RFC 13 §2.2 and safe.
//
// ponytail: a disk name says nothing of what lies behind it, so an iSCSI
// LUN, an NVMe-oF namespace or a virtual machine's disk, each possibly thin
// on one remote pool with a journal's, is taken as its own disk; and a ZFS
// pool is compared by its name alone, though its vdevs may be a file or a
// thin volume beside a journal's. Read the pool's vdevs, or refuse such
// disks, once a node is found salvaging onto shared remote space.
var diskPrefixes = []string{"sd", "nvme", "vd", "xvd", "hd", "mmcblk"}

// mount is one mountinfo line, as the path check reads it.
type mount struct {
	majMin, point, fsType, source string
}

// linuxPathID is the identity of the directory p, whose stat device is
// device and devMajMin as mountinfo writes it, read from the mount table and
// the block devices under root, the filesystem rooted at "/": the mount
// source of the mount p lies in (a btrfs filesystem's device, a ZFS dataset's
// pool) and the leaf block devices its device reaches through each
// device-mapper layer's slaves. A thin volume reaches its pool's devices, so
// it shares them with every volume of the pool; two plain LVs on one physical
// volume share it too, and so do two partitions' volumes on one disk's
// device-mapper, which is stricter than RFC 13 §2.2 and safe. A mount that
// is neither on a block device nor a known pool (overlay, a network or FUSE
// filesystem, tmpfs) cannot be checked, nor can a leaf no diskPrefixes
// names.
func linuxPathID(root fs.FS, p string, device uint64, devMajMin string) (pathID, error) {
	b, err := fs.ReadFile(root, procMountinfo)
	if err != nil {
		return pathID{}, err
	}
	m, err := mountOf(string(b), p, devMajMin)
	if err != nil {
		return pathID{}, err
	}
	id := pathID{device: device}
	switch m.fsType {
	case "zfs":
		pool, _, _ := strings.Cut(m.source, "/")
		id.pool = "ZFS pool " + pool
		return id, nil
	}
	name, err := blockDevice(root, m)
	if err != nil {
		return pathID{}, err
	}
	if m.fsType == "btrfs" && name != "" {
		// A btrfs filesystem is named by its UUID, so two subvolumes mounted
		// through different members of one filesystem share it.
		uuid, err := btrfsUUID(root, name)
		if err != nil {
			return pathID{}, err
		}
		id.pool = "btrfs filesystem " + uuid
	}
	// decision: a mount on no block device (overlay, tmpfs, a network or FUSE
	// filesystem) is refused, since the free space behind it cannot be traced;
	// a container must mount a real volume at salvage.path. Withdraw it for a
	// filesystem once a reader traces its backing store, as for overlay's.
	if name == "" {
		return pathID{}, fmt.Errorf("%s is a %s mount on no block device, whose free space cannot be checked", m.point, m.fsType)
	}
	id.leaves, err = leaves(root, name)
	return id, err
}

// btrfsUUID is the UUID of the btrfs filesystem the block device name is a
// member of, the /sys/fs/btrfs entry listing it among its devices. A member
// no entry lists cannot be checked.
func btrfsUUID(root fs.FS, name string) (string, error) {
	fss, err := fs.ReadDir(root, sysBtrfs)
	if err != nil {
		return "", fmt.Errorf("btrfs filesystems: %w", err)
	}
	for _, f := range fss {
		if _, err := fs.Stat(root, path.Join(sysBtrfs, f.Name(), "devices", name)); err == nil {
			return f.Name(), nil
		}
	}
	return "", fmt.Errorf("btrfs device %s is in no filesystem under /%s, whose free space cannot be checked", name, sysBtrfs)
}

// mountOf returns the mount p lies in: of the mounts whose point is a prefix
// of p, the longest whose device is devMajMin, which skips a mount a later
// one at a parent hides; failing that, the longest mount if it is btrfs, whose
// subvolume's device is not its mount's; the later line where two share a
// point. Any other mount not on devMajMin is not p's, so none is returned.
//
// ponytail: a btrfs path under a hidden mount is matched by prefix alone.
// Walk the parent IDs, as the journal's own platform check does, if one is
// ever found matched to a hidden mount.
func mountOf(table, p, devMajMin string) (mount, error) {
	var best, onDev mount // a found mount has a non-empty point
	for line := range strings.Lines(table) {
		f := strings.Fields(line)
		sep := -1
		for i := mountFixed; i < len(f); i++ {
			if f[i] == "-" {
				sep = i
				break
			}
		}
		if sep < 0 || len(f) <= sep+mountAfterSep {
			return mount{}, fmt.Errorf("mountinfo: malformed line %q", line)
		}
		point, ok := unescapeMount(f[mountPoint])
		if !ok {
			return mount{}, fmt.Errorf("mountinfo: malformed mount point %q", f[mountPoint])
		}
		source, ok := unescapeMount(f[sep+mountAfterSep])
		if !ok {
			return mount{}, fmt.Errorf("mountinfo: malformed source %q", f[sep+mountAfterSep])
		}
		if !under(p, point) {
			continue
		}
		m := mount{majMin: f[mountMajMin], point: point, fsType: f[sep+1], source: source}
		if len(point) >= len(best.point) {
			best = m
		}
		if m.majMin == devMajMin && len(point) >= len(onDev.point) {
			onDev = m
		}
	}
	switch {
	case onDev.point != "":
		return onDev, nil
	case best.fsType == "btrfs":
		return best, nil
	}
	return mount{}, fmt.Errorf("mountinfo: no mount holds %s, whose free space cannot be checked", p)
}

// under reports whether p is point or lies beneath it.
func under(p, point string) bool {
	return point == "/" || p == point || strings.HasPrefix(p, point+"/")
}

// unescapeMount decodes a mountinfo field: the kernel writes a space, tab,
// newline or backslash as a backslash and three octal digits.
func unescapeMount(s string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+octalEscapeLen > len(s) {
			return "", false
		}
		v, err := strconv.ParseUint(s[i+1:i+octalEscapeLen], 8, 8)
		if err != nil {
			return "", false
		}
		b.WriteByte(byte(v))
		i += octalEscapeLen - 1
	}
	return b.String(), true
}

// blockDevice names the block device under sys/block that m is mounted from:
// the disk or partition whose dev is m's major:minor, or failing that (btrfs
// reports an anonymous one) the one its source names, a device-mapper source
// by its dm/name. It returns "" for a mount from no block device.
func blockDevice(root fs.FS, m mount) (string, error) {
	disks, err := fs.ReadDir(root, sysBlock)
	if err != nil {
		return "", err
	}
	dm, isDM := strings.CutPrefix(m.source, mapperPrefix)
	byName := ""
	// match reports whether the device name, whose sysfs directory is dir, is
	// m's by its dev, and notes it when its source names it.
	match := func(name, dir string) bool {
		if readTrim(root, path.Join(dir, "dev")) == m.majMin {
			return true
		}
		if isDM && readTrim(root, path.Join(dir, "dm", "name")) == dm ||
			!isDM && strings.HasPrefix(m.source, "/dev/") && path.Base(m.source) == name {
			byName = name
		}
		return false
	}
	for _, d := range disks {
		dir := path.Join(sysBlock, d.Name())
		if match(d.Name(), dir) {
			return d.Name(), nil
		}
		parts, err := fs.ReadDir(root, dir)
		if err != nil {
			return "", err
		}
		for _, p := range parts {
			pdir := path.Join(dir, p.Name())
			if _, err := fs.Stat(root, path.Join(pdir, "partition")); err != nil {
				continue
			}
			if match(p.Name(), pdir) {
				return p.Name(), nil
			}
		}
	}
	return byName, nil
}

// readTrim is a sysfs attribute's value, "" when it cannot be read.
func readTrim(root fs.FS, name string) string {
	b, err := fs.ReadFile(root, name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// leaves is the block devices name reaches through its slaves that have none
// of their own, each a disk or a disk's partition, which sys/block does not
// list.
func leaves(root fs.FS, name string) ([]string, error) {
	// A partition is listed under its disk, not sys/block: one of a disk with
	// slaves, a partitioned RAID or device-mapper device, reaches its slaves.
	if parts, _ := fs.Glob(root, path.Join(sysBlock, "*", name, "partition")); len(parts) > 0 {
		parent := path.Base(path.Dir(path.Dir(parts[0])))
		if slaves, _ := fs.ReadDir(root, path.Join(sysBlock, parent, "slaves")); len(slaves) > 0 {
			return leaves(root, parent)
		}
	}
	slaves, err := fs.ReadDir(root, path.Join(sysBlock, name, "slaves"))
	if errors.Is(err, fs.ErrNotExist) || (err == nil && len(slaves) == 0) {
		for _, prefix := range diskPrefixes {
			if strings.HasPrefix(name, prefix) {
				return []string{name}, nil
			}
		}
		return nil, fmt.Errorf("block device %s is no disk, and may take its free space from a file or a pool that cannot be checked", name)
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range slaves {
		l, err := leaves(root, s.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, l...)
	}
	return out, nil
}
