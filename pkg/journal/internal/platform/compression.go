package platform

// fileAttributeCompressed is FILE_ATTRIBUTE_COMPRESSED, the attribute NTFS
// reports for a file or directory with compression on (winnt.h). It is
// declared here so the verdict builds and is tested on every platform; a
// Windows test pins it to its golang.org/x/sys constant.
const fileAttributeCompressed uint32 = 0x800

// attrFile is a file in the journal directory with the attributes Windows
// reported for it.
type attrFile struct {
	path  string
	attrs uint32
}

// checkCompression decides RFC 28 Appendix A's compression rule on gathered
// attributes: a compressed file keeps no blocks for its runs of zeros, so a
// segment's allocation does not hold. It refuses the directory when dirAttrs
// has the compressed attribute, else the first file that has it; the
// attribute is reported, never cleared.
//
// decision: every regular file in the directory is checked, not only the
// segments RFC 28 names, as the copy-on-write rule checks every file: a
// compressed file there is either inherited from a directory that was
// compressed, or set by hand, and the operator clears it either way.
// Withdraw this if the journal's directory comes to hold a file the operator
// may compress.
//
// decision: only NTFS's attribute is read. ZFS with compression is the
// exception RFC 28 names and is accepted; Btrfs compression is off on the
// copy-on-write-disabled files the Btrfs rules already require.
func checkCompression(dir string, dirAttrs uint32, files []attrFile) error {
	if dirAttrs&fileAttributeCompressed != 0 {
		return &refusal{rule: ruleCompression, dir: dir, path: dir}
	}

	for _, f := range files {
		if f.attrs&fileAttributeCompressed != 0 {
			return &refusal{rule: ruleCompression, dir: dir, path: f.path}
		}
	}

	return nil
}
