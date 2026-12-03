package stress

// Scale sizes a scenario run.
type Scale struct {
	// TreeDepth is the levels of directories the tree scenario makes below
	// the root, and TreeFanout the directories it makes in each.
	TreeDepth, TreeFanout int
	// MaxFilesPerDir bounds the files the tree scenario writes in each
	// directory; each directory draws its count from zero to it.
	MaxFilesPerDir int
	// MaxWritesPerFile bounds a file's writes, MaxWrite the bytes of one
	// write, and MaxHole the bytes left unwritten before one.
	MaxWritesPerFile, MaxWrite, MaxHole int
}

// Small is the scale a pull request's run and a hosted runner afford: a few
// megabytes in a few hundred calls.
func Small() Scale {
	return Scale{
		TreeDepth:        3,
		TreeFanout:       3,
		MaxFilesPerDir:   4,
		MaxWritesPerFile: 4,
		MaxWrite:         16 << 10,
		MaxHole:          8 << 10,
	}
}
