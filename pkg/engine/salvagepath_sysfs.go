package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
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
	octalEscapeLen = 4 // a backslash and three octal digits
)

// mount is one mountinfo line, as the path check reads it.
type mount struct {
	majMin, point, fsType, source string
}

// linuxPathID is the identity of the directory p, whose stat device is
// device, read from the mount table and the block devices under root, the
// filesystem rooted at "/": the mount source of the mount p lies in (a btrfs
// filesystem's device, a ZFS dataset's pool) and the leaf block devices its
// device reaches through each device-mapper layer's slaves. A thin volume
// reaches its pool's devices, so it shares them with every volume of the
// pool; two plain LVs on one physical volume share it too, which is stricter
// than RFC 13 §2.2 and safe.
func linuxPathID(root fs.FS, p string, device uint64) (pathID, error) {
	b, err := fs.ReadFile(root, procMountinfo)
	if err != nil {
		return pathID{}, err
	}
	m, err := mountOf(string(b), p)
	if err != nil {
		return pathID{}, err
	}
	id := pathID{device: device}
	switch m.fsType {
	case "zfs":
		pool, _, _ := strings.Cut(m.source, "/")
		id.pool = "ZFS pool " + pool
	case "btrfs":
		id.pool = "btrfs filesystem " + m.source
	}
	name, err := blockDevice(root, m)
	if err != nil || name == "" {
		return id, err
	}
	id.leaves, err = leaves(root, name)
	return id, err
}

// mountOf returns the mount p lies in: the one whose mount point is p's
// longest prefix, the later line where two share it.
//
// ponytail: the longest prefix ignores a mount hidden under another stacked
// at a parent, which the journal's own platform check walks. Walk the
// parent IDs as it does if a salvage path is ever matched to a hidden mount.
func mountOf(table, p string) (mount, error) {
	var best mount
	found := false
	for line := range strings.Lines(table) {
		f := strings.Fields(line)
		sep := slices.Index(f[min(mountFixed, len(f)):], "-") + mountFixed
		if sep < mountFixed || len(f) <= sep+mountAfterSep {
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
		if !under(p, point) || (found && len(point) < len(best.point)) {
			continue
		}
		best, found = mount{majMin: f[mountMajMin], point: point, fsType: f[sep+1], source: source}, true
	}
	if !found {
		return mount{}, fmt.Errorf("mountinfo: no mount holds %s", p)
	}
	return best, nil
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
	var devs [][2]string // name, sysfs directory: every disk and partition
	for _, d := range disks {
		dir := path.Join(sysBlock, d.Name())
		devs = append(devs, [2]string{d.Name(), dir})
		parts, err := fs.ReadDir(root, dir)
		if err != nil {
			return "", err
		}
		for _, p := range parts {
			if _, err := fs.Stat(root, path.Join(dir, p.Name(), "partition")); err == nil {
				devs = append(devs, [2]string{p.Name(), path.Join(dir, p.Name())})
			}
		}
	}
	dm, isDM := strings.CutPrefix(m.source, mapperPrefix)
	byName := ""
	for _, d := range devs {
		name, dir := d[0], d[1]
		switch {
		case readTrim(root, path.Join(dir, "dev")) == m.majMin:
			return name, nil
		case isDM && readTrim(root, path.Join(dir, "dm", "name")) == dm,
			!isDM && strings.HasPrefix(m.source, "/dev/") && path.Base(m.source) == name:
			byName = name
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
