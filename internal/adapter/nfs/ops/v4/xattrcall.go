package v4

// The calls of GETXATTR and LISTXATTRS: each operation's arguments, whose
// codec is generated, and the reply room its row's Bound hook leaves it. They
// live apart from their operations' files because the codec generator reads
// every struct of the files it is given, and these carry a field no wire does.

// getxattrCall is GETXATTR's arguments and the most value bytes its reply has
// room for, which getxattrBound sets before the call runs.
type getxattrCall struct {
	getxattrArgs
	room uint32
}

// listxattrsCall is LISTXATTRS's arguments and the bytes of LISTXATTRS4resok
// its reply has room for, lxa_maxcount clamped to the room, which
// listxattrsBound sets before the call runs.
type listxattrsCall struct {
	listxattrsArgs
	room uint32
}
