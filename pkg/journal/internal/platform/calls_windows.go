package platform

import "golang.org/x/sys/windows"

// calls is the table of system calls the storage makes on a file's handle or
// on the directory's, and checkDirVolume makes on the directory, its listing
// and its volume.
// Each entry is the golang.org/x/sys/windows function itself, never a
// wrapper, and an argument the call takes as a command is passed as data, so
// a test that swaps the table sees each call with its arguments as Windows
// would.
type calls struct {
	createFile func(
		name *uint16,
		access uint32,
		mode uint32,
		sa *windows.SecurityAttributes,
		createmode uint32,
		attrs uint32,
		templatefile windows.Handle,
	) (windows.Handle, error)
	flushFileBuffers           func(handle windows.Handle) error
	closeHandle                func(handle windows.Handle) error
	getFileInformationByHandle func(
		handle windows.Handle,
		data *windows.ByHandleFileInformation,
	) error
	setFileInformationByHandle func(
		handle windows.Handle,
		class uint32,
		inBuffer *byte,
		inBufferLen uint32,
	) error
	writeFile func(
		handle windows.Handle,
		p []byte,
		done *uint32,
		overlapped *windows.Overlapped,
	) error
	readFile func(
		handle windows.Handle,
		p []byte,
		done *uint32,
		overlapped *windows.Overlapped,
	) error
	getVolumePathName func(
		fileName *uint16,
		volumePathName *uint16,
		bufferLength uint32,
	) error
	getVolumeNameForVolumeMountPoint func(
		volumeMountPoint *uint16,
		volumeName *uint16,
		bufferlength uint32,
	) error
	getDiskFreeSpaceEx func(
		directoryName *uint16,
		freeBytesAvailableToCaller *uint64,
		totalNumberOfBytes *uint64,
		totalNumberOfFreeBytes *uint64,
	) error
	deviceIoControl func(
		handle windows.Handle,
		ioControlCode uint32,
		inBuffer *byte,
		inBufferSize uint32,
		outBuffer *byte,
		outBufferSize uint32,
		bytesReturned *uint32,
		overlapped *windows.Overlapped,
	) error
	findFirstFile func(name *uint16, data *windows.Win32finddata) (windows.Handle, error)
	findNextFile  func(handle windows.Handle, data *windows.Win32finddata) error
	findClose     func(handle windows.Handle) error
}

// realTable is the table NewOS gives every OS.
var realTable = calls{
	createFile:                       windows.CreateFile,
	flushFileBuffers:                 windows.FlushFileBuffers,
	closeHandle:                      windows.CloseHandle,
	getFileInformationByHandle:       windows.GetFileInformationByHandle,
	setFileInformationByHandle:       windows.SetFileInformationByHandle,
	writeFile:                        windows.WriteFile,
	readFile:                         windows.ReadFile,
	getVolumePathName:                windows.GetVolumePathName,
	getVolumeNameForVolumeMountPoint: windows.GetVolumeNameForVolumeMountPoint,
	getDiskFreeSpaceEx:               windows.GetDiskFreeSpaceEx,
	deviceIoControl:                  windows.DeviceIoControl,
	findFirstFile:                    windows.FindFirstFile,
	findNextFile:                     windows.FindNextFile,
	findClose:                        windows.FindClose,
}

// unsynced returns c with FlushFileBuffers answering at once, without
// reaching the kernel.
func unsynced(c calls) calls {
	c.flushFileBuffers = func(windows.Handle) error { return nil }
	return c
}
