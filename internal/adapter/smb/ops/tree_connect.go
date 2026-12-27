package ops

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// treeConnectRequest is MS-SMB2 2.2.9's TREE_CONNECT request. The path's
// maximum holds a server's name of 255 characters, which a DNS or NetBIOS name
// or an address spells in one UTF-16 unit each, and the longest share name, 80
// characters of two units each.
//
// decision: Flags has no field. CLUSTER_RECONNECT and REDIRECT_TO_OWNER ask for
// a clustered server's answers, which this one has none of. EXTENSION_PRESENT
// is treeConnectMessage's to read, and the extension's contexts carry a remoted
// identity, which MS-SMB2 3.3.5.7 has a server without the extension pass
// over. Overturned when a remoted identity is to be served.
type treeConnectRequest struct {
	_    uint16 `smb2:"size=9"`
	_    uint16 // Flags; Reserved before 3.1.1
	_    uint16 `smb2:"name=PathOffset"`
	_    uint16 `smb2:"name=PathLength"`
	Path string `smb2:"offset=PathOffset,len=PathLength,max=1024,utf16"`
}

// maxTreePath is the Path tag's max.
const maxTreePath = 1024

// The fields of a TREE_CONNECT request's body that place a 3.1.1 extension
// (MS-SMB2 2.2.9, 2.2.9.1).
const (
	treeFlagsAt      = 2 // Flags, after StructureSize
	treePathOffsetAt = 4 // PathOffset, after Flags
	treeFixedLen     = 8 // the body up to its variable part

	// treeExtensionLen is the extension before its path:
	// TreeConnectContextOffset, TreeConnectContextCount and Reserved.
	treeExtensionLen = 4 + 2 + 10

	treeExtensionPresent = 0x0004 // EXTENSION_PRESENT
)

// treeConnectMessage is a treeConnectRequest as it arrives: at 3.1.1, with
// EXTENSION_PRESENT, an extension stands before the path, and a PathOffset
// inside it is refused rather than read as a path.
type treeConnectMessage struct{ treeConnectRequest }

func (m *treeConnectMessage) DecodeWire(b []byte, v uint32) (int, error) {
	n, err := m.treeConnectRequest.DecodeWire(b, v)
	if err != nil || v != wire.Dialect311 || binary.LittleEndian.Uint16(b[treeFlagsAt:])&treeExtensionPresent == 0 {
		return n, err
	}
	if at := binary.LittleEndian.Uint16(b[treePathOffsetAt:]); at < wire.HeaderLen+treeFixedLen+treeExtensionLen {
		return n, fmt.Errorf("%w: a TREE_CONNECT whose path starts at %d, inside its extension", core.ErrDecode, at)
	}
	return n, nil
}

// treeConnectResponse is MS-SMB2 2.2.10's TREE_CONNECT response.
type treeConnectResponse struct {
	_             uint16 `smb2:"size=16"`
	ShareType     uint8
	_             uint8
	ShareFlags    uint32
	Capabilities  uint32
	MaximalAccess uint32
}

// The values of a TREE_CONNECT response's fields (MS-SMB2 2.2.10). Every share
// caches manually, whose flag is 0, and reports no hash and none of the DFS,
// scale-out and asymmetric capabilities (RFC 22 Appendix C), so those have no
// name here.
const (
	shareDisk = 1
	sharePipe = 2

	shareAccessBasedEnumeration = 0x00000800
	shareEncryptData            = 0x00008000

	shareContinuousAvailability = 0x00000010
	shareCluster                = 0x00000040
)

// ipcShare is the name of the named pipes' endpoint, which is no share.
const ipcShare = "IPC$"

// ipcAccess is the maximal access to IPC$, the reference server's: read data,
// read extended attributes, read attributes and execute, with every standard
// right.
const ipcAccess = 0x001F00A9

// errNotAdmitted is a TREE_CONNECT to a share the session's kind, or its
// connection's lack of a cipher, keeps it from.
var errNotAdmitted = errors.New("smb: a tree connect its session or its connection is not admitted to")

// treeConnect connects the session to the share its path names, or to IPC$,
// which reaches no file and makes no service call (MS-SMB2 3.3.5.7, RFC 22
// §5.1). The tree is made after the last refusal.
func (h *Handlers) treeConnect(ctx context.Context, r *core.Request, a treeConnectMessage) (treeConnectResponse, error) {
	s := r.State.(*protocol.State)
	name, err := shareName(a.Path)
	if err != nil {
		return treeConnectResponse{}, err
	}
	switch s.Session.Kind {
	case protocol.SessionAuthenticated, protocol.SessionGuest, protocol.SessionNull:
	default: // a kind never set proves nothing
		return treeConnectResponse{}, errNotAdmitted
	}
	tree := protocol.Tree{Pipe: true}
	res := treeConnectResponse{ShareType: sharePipe, MaximalAccess: ipcAccess}
	if !strings.EqualFold(name, ipcShare) {
		if tree, res, err = h.connectShare(ctx, r.Call, s, name); err != nil {
			return treeConnectResponse{}, err
		}
	}
	made, err := s.Session.Trees.Add(tree)
	if err != nil {
		return treeConnectResponse{}, err
	}
	s.Tree, s.TreeMade = made, true
	return res, nil
}

// connectShare is the tree and the reply of the share called name, or why the
// session may not connect to it.
//
// decision: a null session is refused before the share is looked up, so it is
// answered the same for a share that exists and one that does not. A guest
// session is refused by the share's policy, so after it: a guest learns which
// shares exist. Neither rule is read from the caller's identity, which is the
// same for both kinds (RFC 22 §4.1). Overturned if share names are found to be
// secret from a guest.
func (h *Handlers) connectShare(ctx context.Context, c vfs.Call, s *protocol.State, name string) (protocol.Tree, treeConnectResponse, error) {
	refuse := func(err error) (protocol.Tree, treeConnectResponse, error) {
		return protocol.Tree{}, treeConnectResponse{}, err
	}
	if s.Session.Kind == protocol.SessionNull {
		return refuse(errNotAdmitted)
	}
	root, info, err := h.VFS.Root(ctx, c, vfs.ShareRef{Name: name})
	if err != nil {
		return refuse(err)
	}
	encrypts := info.SMB&vfs.SMBEncrypt != 0
	if s.Session.Kind == protocol.SessionGuest && (encrypts || info.SMB&vfs.SMBGuest == 0) {
		return refuse(errNotAdmitted)
	}
	// A session that does not encrypt may connect, and learns from the reply
	// that it must; a client with no cipher never could (RFC 22 §5.1).
	caps := s.Conn.Negotiated.Load().Caps
	if encrypts && caps.Encryption == protocol.CipherNone {
		return refuse(errNotAdmitted)
	}
	fs, err := h.VFS.StatFS(ctx, c, root)
	if err != nil {
		return refuse(err)
	}

	tree := protocol.Tree{
		Share: fs.Share, Root: root, Encrypt: encrypts, Available: info.SMB&vfs.SMBContinuouslyAvailable != 0,
		FileIDHigh: fs.FileIDHigh, Fold: fs.Capabilities.Fold, Names: fs.Capabilities.Names,
	}
	res := treeConnectResponse{ShareType: shareDisk, MaximalAccess: uint32(info.MaximalAccess)}
	if encrypts {
		res.ShareFlags |= shareEncryptData
	}
	if info.SMB&vfs.SMBAccessBasedEnumeration != 0 {
		res.ShareFlags |= shareAccessBasedEnumeration
	}
	// decision: the two availability bits go to a connection that is granted
	// durable v2 handles, which exist from 3.0 on, as the bits do (MS-SMB2
	// 2.2.10): a client that cannot ask for a persistent handle has no use for
	// them. Overturned if a client is found that needs them without.
	if tree.Available && caps.Durable >= protocol.DurableV2 {
		res.Capabilities |= shareContinuousAvailability | shareCluster
	}
	return tree, res, nil
}

// shareName is the share path names, `\\server\share`. The server's name is
// not compared with this one's: a client may reach the node by any.
//
// A path of another form is refused here, before any call: an empty name would
// reach Root as the pseudo-root's.
func shareName(path string) (string, error) {
	rest, ok := strings.CutPrefix(path, `\\`)
	server, share, _ := strings.Cut(rest, `\`)
	if !ok || server == "" || share == "" || strings.Contains(share, `\`) {
		return "", fmt.Errorf(`%w: a TREE_CONNECT whose path is not \\server\share`, core.ErrDecode)
	}
	return share, nil
}
