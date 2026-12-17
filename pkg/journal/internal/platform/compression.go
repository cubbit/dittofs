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
// has the compressed attribute, else the first file that has it. Nothing here
// clears the attribute.
//
// decision: every regular file is checked, not only segments, as the
// copy-on-write rule checks every file, so the check fails closed. Withdraw
// it if the directory comes to hold a file an operator may compress.
//
// decision: the check runs at Init and at open, and in the read-only probe
// before its spare, not before each spare a serving journal makes, so
// compression set while the journal serves is refused at the next open. It
// is an operator's act, and a spare made compressed costs capacity, not
// data: an append that finds no space returns its error to the caller.
// Withdraw it if the journal must refuse a compressed spare as it is made.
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
