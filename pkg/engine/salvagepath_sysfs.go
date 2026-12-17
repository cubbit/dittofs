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
	procMountinfo  = "proc/self/mountinfo"
	mapperPrefix   = "/dev/mapper/"
	zvolPrefix     = "zd" // a ZFS volume's block device, zd0 and on
	octalEscapeLen = 4    // a backslash and three octal digits
)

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
// filesystem, tmpfs) cannot be checked, nor can a loop device or a ZFS
// volume, whose space lies in a file or a pool the leaves do not show.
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
	case "btrfs":
		id.pool = "btrfs filesystem " + m.source
	}
	name, err := blockDevice(root, m)
	if err != nil {
		return pathID{}, err
	}
	if name == "" {
		return pathID{}, fmt.Errorf("%s lies on %s, a %s mount on no block device, whose free space cannot be checked", p, m.point, m.fsType)
	}
	id.leaves, err = leaves(root, name)
	return id, err
}

// mountOf returns the mount p lies in: of the mounts whose point is a prefix
// of p, the longest whose device is devMajMin, which skips a mount a later
// one at a parent hides; failing that (a btrfs subvolume's device is not its
// mount's), the longest; the later line where two share a point.
//
// ponytail: a btrfs path under a hidden mount is matched by prefix alone.
// Walk the parent IDs, as the journal's own platform check does, if one is
// ever found matched to a hidden mount.
func mountOf(table, p, devMajMin string) (mount, error) {
	var best, onDev mount
	found, foundDev := false, false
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
		if !found || len(point) >= len(best.point) {
			best, found = m, true
		}
		if m.majMin == devMajMin && (!foundDev || len(point) >= len(onDev.point)) {
			onDev, foundDev = m, true
		}
	}
	switch {
	case foundDev:
		return onDev, nil
	case found:
		return best, nil
	}
	return mount{}, fmt.Errorf("mountinfo: no mount holds %s", p)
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
// of their own; a partition, which sys/block does not list, is one.
func leaves(root fs.FS, name string) ([]string, error) {
	if _, err := fs.Stat(root, path.Join(sysBlock, name, "loop")); err == nil || strings.HasPrefix(name, zvolPrefix) {
		return nil, fmt.Errorf("block device %s lies in a file or a ZFS pool, whose free space cannot be checked", name)
	}
	slaves, err := fs.ReadDir(root, path.Join(sysBlock, name, "slaves"))
	if errors.Is(err, fs.ErrNotExist) || (err == nil && len(slaves) == 0) {
		return []string{name}, nil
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
