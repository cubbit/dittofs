package wire

import "encoding/binary"

// TreeConnect is the body of MS-SMB2 2.2.9's TREE_CONNECT request. The path's
// maximum holds a server's name of 255 characters, which a DNS or NetBIOS name
// or an address spells in one UTF-16 unit each, and the longest share name, 80
// characters of two units each.
//
// decision: Flags has no field. CLUSTER_RECONNECT and REDIRECT_TO_OWNER ask for
// a clustered server's answers, which this one has none of. EXTENSION_PRESENT
// is TreeConnectRequest's to read, and the extension's contexts carry a remoted
// identity, which MS-SMB2 3.3.5.7 has a server without the extension pass
// over. Overturned when a remoted identity is to be served.
type TreeConnect struct {
	_    uint16 `smb2:"size=9"`
	_    uint16 // Flags; Reserved before 3.1.1
	_    uint16 `smb2:"name=PathOffset"`
	_    uint16 `smb2:"name=PathLength"`
	Path string `smb2:"offset=PathOffset,len=PathLength,max=1024,utf16"`
}

// MaxTreePath is the Path tag's max.
const MaxTreePath = 1024

// The fields of a TREE_CONNECT request's body that place a 3.1.1 extension
// (MS-SMB2 2.2.9, 2.2.9.1).
const (
	treeFlagsAt      = 2 // Flags, after StructureSize
	treePathOffsetAt = 4 // PathOffset, after Flags
	treeFixedLen     = 8 // the body up to its variable part

	// The extension before its path.
	treeContextOffsetLen = 4 // TreeConnectContextOffset
	treeContextCountLen  = 2 // TreeConnectContextCount
	treeReservedLen      = 10
	treeExtensionLen     = treeContextOffsetLen + treeContextCountLen + treeReservedLen

	treeExtensionPresent = 0x0004 // EXTENSION_PRESENT
)

// TreeConnectRequest is a TreeConnect as it arrives: at 3.1.1, with
// EXTENSION_PRESENT, an extension stands before the path, and a PathOffset
// inside it is refused rather than read as a path.
type TreeConnectRequest struct{ TreeConnect }

// DecodeWire decodes the body and refuses a path inside its extension.
func (x *TreeConnectRequest) DecodeWire(b []byte, v uint32) (int, error) {
	n, err := x.TreeConnect.DecodeWire(b, v)
	if err != nil || v != Dialect311 || binary.LittleEndian.Uint16(b[treeFlagsAt:])&treeExtensionPresent == 0 {
		return n, err
	}
	if binary.LittleEndian.Uint16(b[treePathOffsetAt:]) < HeaderLen+treeFixedLen+treeExtensionLen {
		return n, errBefore
	}
	return n, nil
}
