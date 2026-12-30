package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The fixed parts of the classes that end in a name or a list (MS-FSCC 2.4.2,
// 2.4.5, 2.4.35, 2.4.49), and the shortest buffer each takes: that part and one
// character of the name, padded to the structure's alignment, that of its longest
// field (MS-FSA 2.1.5.12).
const (
	align4 = 4
	align8 = 8

	allFixed  = 100
	nameFixed = 4 // the name's length

	allLeast           = (allFixed + codeUnit + align8 - 1) &^ (align8 - 1)
	normalizedLeast    = (nameFixed + codeUnit + align4 - 1) &^ (align4 - 1)
	streamLeast        = (streamLen + codeUnit + align8 - 1) &^ (align8 - 1)
	alternateNameLeast = normalizedLeast
)

// fileClasses is the file information classes (MS-FSCC 2.4).
//
// decision: a class asks of the open the right MS-SMB2 3.3.5.20.1 names for it,
// and none where it names none, so a file's streams and its size are told to an
// open granted nothing but SYNCHRONIZE, as Windows and Samba tell them, to a
// caller who may read the file's attributes: the service asks that right of the
// caller itself. Its extended attributes' size asks another, as eaLen says.
// Overturned if MS-SMB2 names a right for one.
var fileClasses = map[uint8]infoClass{
	wire.FileBasicInfo:          fixed(&wire.FileBasicInformation{}, query.basic).asking(vfs.ReadAttributes),
	wire.FileStandardInfo:       fixed(&wire.FileStandardInformation{}, query.standard),
	wire.FileInternalInfo:       fixed(&wire.FileInternalInformation{}, query.internal),
	wire.FileEaInfo:             fixed(&wire.FileEaInformation{}, query.eaSize),
	wire.FileAccessInfo:         fixed(&wire.FileAccessInformation{}, query.access),
	wire.FilePositionInfo:       fixed(&wire.FilePositionInformation{}, query.position),
	wire.FileFullEaInfo:         {most: maxTransfer, right: vfs.ReadNamedAttrs, run: query.fullEa},
	wire.FileModeInfo:           fixed(&wire.FileModeInformation{}, query.mode),
	wire.FileAlignmentInfo:      fixed(&wire.FileAlignmentInformation{}, query.alignment),
	wire.FileAllInfo:            {least: allLeast, most: longest(&wire.FileAllInformation{}), right: vfs.ReadAttributes, run: query.all},
	wire.FileAlternateNameInfo:  {least: alternateNameLeast, most: alternateNameLeast, run: query.alternateName},
	wire.FileStreamInfo:         {least: streamLeast, most: dataStreamLen, run: query.streams},
	wire.FileCompressionInfo:    fixed(&wire.FileCompressionInformation{}, query.compression),
	wire.FileNetworkOpenInfo:    fixed(&wire.FileNetworkOpenInformation{}, query.networkOpen).asking(vfs.ReadAttributes),
	wire.FileAttributeTagInfo:   fixed(&wire.FileAttributeTagInformation{}, query.attributeTag).asking(vfs.ReadAttributes),
	wire.FileNormalizedNameInfo: infoClass{least: normalizedLeast, most: longest(&wire.FileNormalizedNameInformation{}), run: query.normalizedName}.from(wire.Dialect311),
	wire.FileIDInfo:             fixed(&wire.FileIDInformation{}, query.id).from(wire.Dialect300),
}

// dataStream is the name of a file's unnamed stream, its content.
const dataStream = "::$DATA"

// dataStreamLen is the length of its entry in a list of streams, and streamLen that
// of an entry's fixed part.
const (
	streamLen     = 24
	dataStreamLen = streamLen + codeUnit*len(dataStream)
)

// file is the open's file, and what SMB reports of it.
func (q query) file(ctx context.Context) (vfs.File, translate.FileInfo, error) {
	f, err := q.vfs.GetAttr(ctx, q.call, q.open.Ref.Handle)
	if err != nil {
		return vfs.File{}, translate.FileInfo{}, err
	}
	return f, translate.SMBFileInfo(f), nil
}

// flag is b as a BOOLEAN of MS-FSCC.
func flag(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

func (q query) basic(ctx context.Context) (information, error) {
	_, i, err := q.file(ctx)
	if err != nil {
		return nil, err
	}
	return &wire.FileBasicInformation{
		CreationTime: i.CreationTime, LastAccessTime: i.LastAccessTime, LastWriteTime: i.LastWriteTime, ChangeTime: i.ChangeTime,
		FileAttributes: i.Attributes,
	}, nil
}

func (q query) standard(ctx context.Context) (information, error) {
	f, i, err := q.file(ctx)
	if err != nil {
		return nil, err
	}
	pending, err := q.vfs.DeletePending(ctx, q.call, q.open.Ref.Handle)
	if err != nil {
		return nil, err
	}
	return &wire.FileStandardInformation{
		AllocationSize: i.AllocationSize, EndOfFile: i.EndOfFile,
		NumberOfLinks: translate.Links(f, pending), DeletePending: flag(pending), Directory: flag(f.Type == vfs.TypeDirectory),
	}, nil
}

func (q query) internal(ctx context.Context) (information, error) {
	f, _, err := q.file(ctx)
	if err != nil {
		return nil, err
	}
	return &wire.FileInternalInformation{IndexNumber: f.Number}, nil
}

func (q query) eaSize(ctx context.Context) (information, error) {
	n, err := q.eaLen(ctx)
	if err != nil {
		return nil, err
	}
	return &wire.FileEaInformation{EaSize: n}, nil
}

// eaLen is the EaSize of the open's file: the length of the answer that lists
// all its extended attributes.
//
// decision: MS-FSCC 2.4.13 has EaSize be the length of the attributes and not
// how it is counted. It is the length of a full query's answer here, as Samba
// counts it, so a client may size its buffer by it. A caller who may not list
// them is told 0, since neither class asks a right for it and MS-SMB2 has no
// refusal. Overturned if a client is found that counts it another way.
func (q query) eaLen(ctx context.Context) (uint32, error) {
	_, _, n, err := q.eaPage(ctx, nil, maxTransfer, everyEA)
	if errors.Is(err, vfs.ErrAccess) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return uint32(n), nil //nolint:gosec // no more than maxTransfer
}

// access answers with what the open was granted, not what the file's access
// list grants its caller now (RFC 22 §16.4).
func (q query) access(context.Context) (information, error) {
	return &wire.FileAccessInformation{AccessFlags: uint32(q.open.Access)}, nil
}

// position answers where the client last set it, 0 before: every READ and WRITE
// carries its own offset, so none moves it (MS-SMB2 3.3.5.20.1).
func (q query) position(context.Context) (information, error) {
	return &wire.FilePositionInformation{CurrentByteOffset: q.open.Position}, nil
}

func (q query) mode(context.Context) (information, error) {
	return &wire.FileModeInformation{Mode: q.modeBits()}, nil
}

// modeBits is the open's Mode, of which the server keeps the bits a set changes.
func (q query) modeBits() uint32 {
	var mode uint32
	if q.open.WriteThrough {
		mode |= wire.FileWriteThrough
	}
	if q.open.SequentialOnly {
		mode |= wire.FileSequentialOnly
	}
	return mode
}

// alignment answers FILE_BYTE_ALIGNMENT, 0: a buffer needs none.
func (q query) alignment(context.Context) (information, error) {
	return &wire.FileAlignmentInformation{}, nil
}

// all answers the classes before it in one, and the path the CREATE named, or
// the one a rename through the open gave the file since.
//
// decision: MS-SMB2 3.3.5.20.1 has a server leave the name empty, where Windows
// before 10 and Samba answer the path from the share's root, which old clients
// read. It is that path here. Overturned if a client is found that takes an
// empty name for a sign of something.
//
// ponytail: a path of 32767 UTF-16 code units, the longest a CREATE or a rename
// names, leaves no room for the backslash before it, so its All fails. Refuse
// such a path at both if one is ever met.
func (q query) all(ctx context.Context) (information, error) {
	f, i, err := q.file(ctx)
	if err != nil {
		return nil, err
	}
	pending, err := q.vfs.DeletePending(ctx, q.call, q.open.Ref.Handle)
	if err != nil {
		return nil, err
	}
	eas, err := q.eaLen(ctx)
	if err != nil {
		return nil, err
	}
	return &wire.FileAllInformation{
		CreationTime: i.CreationTime, LastAccessTime: i.LastAccessTime, LastWriteTime: i.LastWriteTime, ChangeTime: i.ChangeTime,
		FileAttributes: i.Attributes,
		AllocationSize: i.AllocationSize, EndOfFile: i.EndOfFile,
		NumberOfLinks: translate.Links(f, pending), DeletePending: flag(pending), Directory: flag(f.Type == vfs.TypeDirectory),
		IndexNumber:       f.Number,
		EaSize:            eas,
		AccessFlags:       uint32(q.open.Access),
		CurrentByteOffset: q.open.Position,
		Mode:              q.modeBits(),
		FileName:          `\` + q.open.Path,
	}, nil
}

// alternateName answers that a file has no 8.3 name, as a volume that makes none
// does (RFC 22 Appendix E.3).
func (q query) alternateName(context.Context) (information, error) { return nil, vfs.ErrNotFound }

// streams answers the one stream a file has, its content, whole or not at all; a
// directory has none.
//
// ponytail: the service has no named streams to list yet, and its Streams
// answers nothing. Call it, and list each, once files carry them.
func (q query) streams(ctx context.Context) (information, error) {
	f, i, err := q.file(ctx)
	if err != nil {
		return nil, err
	}
	if f.Type == vfs.TypeDirectory {
		return &wire.FileStreamInformation{}, nil
	}
	if int(q.req.OutputBufferLength) < dataStreamLen {
		return &wire.FileStreamInformation{}, errInfoCut
	}
	return &wire.FileStreamInformation{Streams: []wire.FileStream{
		{StreamSize: i.EndOfFile, StreamAllocationSize: i.AllocationSize, StreamName: dataStream},
	}}, nil
}

// compression answers that the file is stored as it is, COMPRESSION_FORMAT_NONE.
func (q query) compression(ctx context.Context) (information, error) {
	f, i, err := q.file(ctx)
	if err != nil {
		return nil, err
	}
	if f.Type == vfs.TypeDirectory {
		return &wire.FileCompressionInformation{}, nil
	}
	return &wire.FileCompressionInformation{CompressedFileSize: i.AllocationSize}, nil
}

func (q query) networkOpen(ctx context.Context) (information, error) {
	_, i, err := q.file(ctx)
	if err != nil {
		return nil, err
	}
	return &wire.FileNetworkOpenInformation{
		CreationTime: i.CreationTime, LastAccessTime: i.LastAccessTime, LastWriteTime: i.LastWriteTime, ChangeTime: i.ChangeTime,
		AllocationSize: i.AllocationSize, EndOfFile: i.EndOfFile,
		FileAttributes: i.Attributes,
	}, nil
}

func (q query) attributeTag(ctx context.Context) (information, error) {
	f, i, err := q.file(ctx)
	if err != nil {
		return nil, err
	}
	tag := &wire.FileAttributeTagInformation{FileAttributes: i.Attributes}
	if f.Type == vfs.TypeSymlink {
		tag.ReparseTag = wire.ReparseTagSymlink
	}
	return tag, nil
}

// normalizedName answers the path the CREATE named, or the one a rename through
// the open gave the file since, on a share that compares names as they are.
//
// decision: on a share that folds case the path may spell a name otherwise than
// it is stored, and MS-FSCC 2.1.5 has a normalized name spelled as stored, so
// the class is not supported there, as before SMB 3.1.1, and a client goes by
// the name it opened. Where case tells names apart, the name a client sent with a
// last dot or space, or with the private-use character that stands for one, is
// answered as it was sent, though both reach one file. Overturned once the
// service answers a file's own path.
//
// ponytail: a rename through another open is not seen, as Open.Path has it.
func (q query) normalizedName(context.Context) (information, error) {
	if q.s.Tree.Fold == vfs.FoldUpcase {
		return nil, fmt.Errorf("%w: a normalized name on a share that folds case", core.ErrNotSupported)
	}
	return &wire.FileNormalizedNameInformation{FileName: q.open.Path}, nil
}

func (q query) id(ctx context.Context) (information, error) {
	f, _, err := q.file(ctx)
	if err != nil {
		return nil, err
	}
	return &wire.FileIDInformation{
		VolumeSerialNumber: uint64(translate.VolumeSerial(q.s.Tree.Share)),
		FileID:             translate.FileID128(q.s.Tree.FileIDHigh, f.Number),
	}, nil
}
