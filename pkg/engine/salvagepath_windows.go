package engine

import (
	"fmt"
	"unsafe"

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
)

// salvagePathID is the identity of the directory p on this host: its volume's
// serial and the disks that volume lies on, each with its bus type.
func salvagePathID(p string) (pathID, error) {
	abs, err := existingPath(p)
	if err != nil {
		return pathID{}, err
	}
	name, err := windows.UTF16PtrFromString(abs)
	if err != nil {
		return pathID{}, err
	}
	root := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumePathName(name, &root[0], uint32(len(root))); err != nil {
		return pathID{}, fmt.Errorf("volume of %s: %w", abs, err)
	}
	var serial uint32
	if err := windows.GetVolumeInformation(&root[0], nil, 0, &serial, nil, nil, nil, 0); err != nil {
		return pathID{}, fmt.Errorf("volume of %s: %w", abs, err)
	}
	guid := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumeNameForVolumeMountPoint(&root[0], &guid[0], uint32(len(guid))); err != nil {
		return pathID{}, fmt.Errorf("volume of %s: %w", abs, err)
	}
	// The volume opens as its GUID path without the trailing separator.
	vol := windows.UTF16ToString(guid)
	extents, err := deviceIoControl(vol[:len(vol)-1], ioctlVolumeGetVolumeDiskExtents, nil)
	if err != nil {
		return pathID{}, fmt.Errorf("disks of %s: %w", abs, err)
	}
	query := make([]byte, storagePropertyQuerySize) // StorageDeviceProperty, PropertyStandardQuery: both zero
	return windowsPathID(serial, extents, func(disk uint32) ([]byte, error) {
		return deviceIoControl(fmt.Sprintf(`\\.\PhysicalDrive%d`, disk), ioctlStorageQueryProperty, query)
	})
}

// deviceIoControl opens device for no access, which a query needs, and
// answers code's output for in.
func deviceIoControl(device string, code uint32, in []byte) ([]byte, error) {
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
	if len(in) > 0 {
		inp = unsafe.SliceData(in)
	}
	out := make([]byte, ioctlAnswerSize)
	var n uint32
	if err := windows.DeviceIoControl(h, code, inp, uint32(len(in)), &out[0], uint32(len(out)), &n, nil); err != nil {
		return nil, err
	}
	return out[:n], nil
}
