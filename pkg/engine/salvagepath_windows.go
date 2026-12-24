package engine

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// The control codes the volume's disks are read with (winioctl.h).
const (
	ioctlVolumeGetVolumeDiskExtents = 0x00560000
	ioctlStorageQueryProperty       = 0x002d1400
	// STORAGE_PROPERTY_QUERY for StorageDeviceProperty, PropertyStandardQuery:
	// PropertyId, QueryType and a one-byte AdditionalParameters, padded.
	storagePropertyQuerySize = 3 * dword
	// An answer buffer room enough for the extents of a volume spanning many
	// disks and for a device descriptor with its strings.
	ioctlAnswerSize = 4 * 1024
	// GetFinalPathNameByHandle's VOLUME_NAME_GUID (fileapi.h).
	volumeNameGUID = 0x1
	// The longest path Windows names, in UTF-16 units.
	maxLongPath = 32767
)

// salvagePathID is the identity of the directory p on this host: its volume's
// serial and the disks that volume lies on, each with its bus type. It reads
// them through a handle to p, which follows every reparse point, a junction
// to another volume included, so the volume read is the one an export reaches.
func salvagePathID(p string) (pathID, error) {
	abs, err := existingPath(p)
	if err != nil {
		return pathID{}, err
	}
	name, err := windows.UTF16PtrFromString(abs)
	if err != nil {
		return pathID{}, err
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return pathID{}, &os.PathError{Op: "open", Path: abs, Err: err}
	}
	defer func() { _ = windows.CloseHandle(h) }() // a query handle: its close loses nothing
	var serial uint32
	if err := windows.GetVolumeInformationByHandle(h, nil, 0, &serial, nil, nil, nil, 0); err != nil {
		return pathID{}, fmt.Errorf("volume of %s: %w", abs, err)
	}
	// The final path names the volume by its GUID, \\?\Volume{...}\..., which
	// opens as the volume without what follows its closing brace.
	final := make([]uint16, maxLongPath)
	n, err := windows.GetFinalPathNameByHandle(h, &final[0], maxLongPath, volumeNameGUID)
	if err != nil {
		return pathID{}, fmt.Errorf("volume of %s: %w", abs, err)
	}
	vol, _, found := strings.Cut(windows.UTF16ToString(final[:min(int(n), len(final))]), "}")
	if !found {
		return pathID{}, fmt.Errorf("volume of %s: no volume GUID in its final path", abs)
	}
	extents, err := deviceIoControl(vol+"}", ioctlVolumeGetVolumeDiskExtents, nil)
	if err != nil {
		return pathID{}, fmt.Errorf("disks of %s: %w", abs, err)
	}
	query := new([storagePropertyQuerySize]byte) // StorageDeviceProperty, PropertyStandardQuery: both zero
	return windowsPathID(serial, extents, func(disk uint32) ([]byte, error) {
		return deviceIoControl(fmt.Sprintf(`\\.\PhysicalDrive%d`, disk), ioctlStorageQueryProperty, query)
	})
}

// deviceIoControl opens device for no access, which a query needs, and
// answers code's output for in, the property query or nil for none.
func deviceIoControl(device string, code uint32, in *[storagePropertyQuerySize]byte) ([]byte, error) {
	name, err := windows.UTF16PtrFromString(device)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(h) }() // a query handle: its close loses nothing
	var inp *byte
	var inLen uint32
	if in != nil {
		inp, inLen = &in[0], storagePropertyQuerySize
	}
	out := make([]byte, ioctlAnswerSize)
	var n uint32
	if err := windows.DeviceIoControl(h, code, inp, inLen, &out[0], ioctlAnswerSize, &n, nil); err != nil {
		return nil, err
	}
	return out[:n], nil
}
