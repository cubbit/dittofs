package ops

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The fixed parts of the classes that end in a name (MS-FSCC 2.5.9, 2.5.1), and
// the shortest buffer each takes, which holds one character of the name as a file
// class's does. MS-FSA leaves the character out, and smbtorture's
// smb2.getinfo.qfs_buffercheck wants it in FileFsAttributeInformation's.
const (
	volumeFixed    = 18
	attributeFixed = 12

	volumeLeast    = (volumeFixed + codeUnit + align8 - 1) &^ (align8 - 1)
	attributeLeast = (attributeFixed + codeUnit + align4 - 1) &^ (align4 - 1)
)

// volumeClasses is the file system information classes (MS-FSCC 2.5).
var volumeClasses = map[uint8]infoClass{
	wire.FileFsVolumeInfo:     {least: volumeLeast, most: longest(&wire.FileFsVolumeInformation{}), run: query.volume},
	wire.FileFsSizeInfo:       fixed(&wire.FileFsSizeInformation{}, query.volumeSize),
	wire.FileFsDeviceInfo:     fixed(&wire.FileFsDeviceInformation{}, query.device),
	wire.FileFsAttributeInfo:  {least: attributeLeast, most: longest(&wire.FileFsAttributeInformation{}), run: query.volumeAttributes},
	wire.FileFsControlInfo:    fixed(&wire.FileFsControlInformation{}, query.control),
	wire.FileFsFullSizeInfo:   fixed(&wire.FileFsFullSizeInformation{}, query.volumeFullSize),
	wire.FileFsObjectIDInfo:   fixed(&wire.FileFsObjectIDInformation{}, query.objectID),
	wire.FileFsSectorSizeInfo: fixed(&wire.FileFsSectorSizeInformation{}, query.sectorSize),
}

// volume answers the share as a volume: its serial number from its ID, and its
// name as the label.
//
// ponytail: a share keeps no time of its making, so the volume's is 0, which is
// no time to a client. Answer it once a share has one.
func (q query) volume(context.Context) (information, error) {
	return &wire.FileFsVolumeInformation{
		VolumeSerialNumber: translate.VolumeSerial(q.s.Tree.Share),
		SupportsObjects:    1,
		VolumeLabel:        q.s.Tree.Name,
	}, nil
}

// space is the share's space as the caller sees it, by the quota of whoever the
// share maps them to.
func (q query) space(ctx context.Context) (translate.VolumeSpace, error) {
	fs, err := q.vfs.StatFS(ctx, q.call, q.open.Ref.Handle)
	if err != nil {
		return translate.VolumeSpace{}, err
	}
	usage, quota, err := q.vfs.Quota(ctx, q.call, q.open.Ref.Handle, vfs.Principal{})
	if err != nil {
		return translate.VolumeSpace{}, err
	}
	return translate.Space(fs, usage, quota), nil
}

func (q query) volumeSize(ctx context.Context) (information, error) {
	v, err := q.space(ctx)
	if err != nil {
		return nil, err
	}
	return &wire.FileFsSizeInformation{
		TotalAllocationUnits: v.Total, AvailableAllocationUnits: v.Caller,
		SectorsPerAllocationUnit: translate.SectorsPerUnit, BytesPerSector: translate.BytesPerSector,
	}, nil
}

func (q query) volumeFullSize(ctx context.Context) (information, error) {
	v, err := q.space(ctx)
	if err != nil {
		return nil, err
	}
	return &wire.FileFsFullSizeInformation{
		TotalAllocationUnits: v.Total, CallerAvailableAllocationUnits: v.Caller, ActualAvailableAllocationUnits: v.Free,
		SectorsPerAllocationUnit: translate.SectorsPerUnit, BytesPerSector: translate.BytesPerSector,
	}, nil
}

// The device a volume is on (MS-FSCC 2.5.10).
const (
	deviceDisk       = 0x00000007
	deviceIsMounted  = 0x00000020
	fileSystemName   = "NTFS"
	maxNameComponent = 255
)

// device answers a mounted disk.
//
// ponytail: a share that takes no writes is not marked FILE_READ_ONLY_DEVICE,
// since the tree does not keep it: a client learns it from the first refusal.
func (q query) device(context.Context) (information, error) {
	return &wire.FileFsDeviceInformation{DeviceType: deviceDisk, Characteristics: deviceIsMounted}, nil
}

// volumeAttributes answers what the volume can hold (RFC 22 Appendix E.2), under
// the name of the file system Windows keeps its features for.
func (q query) volumeAttributes(context.Context) (information, error) {
	attributes := uint32(wire.FileCasePreservedNames | wire.FileUnicodeOnDisk | wire.FilePersistentACLs | wire.FileNamedStreams |
		wire.FileSupportsSparseFiles | wire.FileSupportsHardLinks | wire.FileSupportsReparsePoints | wire.FileSupportsObjectIDs |
		wire.FileSupportsExtendedAttributes | wire.FileSupportsBlockRefcounting)
	if q.s.Tree.Fold != vfs.FoldUpcase {
		attributes |= wire.FileCaseSensitiveSearch
	}
	return &wire.FileFsAttributeInformation{
		FileSystemAttributes: attributes, MaximumComponentNameLength: maxNameComponent, FileSystemName: fileSystemName,
	}, nil
}

func (q query) objectID(context.Context) (information, error) {
	return &wire.FileFsObjectIDInformation{ObjectID: q.s.Tree.Share}, nil
}

// The Flags of a volume whose sectors and partition start where its disk's
// physical sectors do (MS-FSCC 2.5.8).
const (
	sectorsAligned   = 0x00000001
	partitionAligned = 0x00000002
)

func (q query) sectorSize(context.Context) (information, error) {
	return &wire.FileFsSectorSizeInformation{
		LogicalBytesPerSector:                                 translate.BytesPerSector,
		PhysicalBytesPerSectorForAtomicity:                    translate.PhysicalSector,
		PhysicalBytesPerSectorForPerformance:                  translate.PhysicalSector,
		FileSystemEffectivePhysicalBytesPerSectorForAtomicity: translate.PhysicalSector,
		Flags: sectorsAligned | partitionAligned,
	}, nil
}
