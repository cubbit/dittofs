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

	// LargeFiles is the files the large scenario streams, each of a size
	// drawn from half of MaxLargeFile to all of it, in writes of LargeWrite
	// bytes, synced every one to MaxSyncEvery writes, a seeded interval,
	// and at the end.
	LargeFiles, MaxLargeFile, LargeWrite, MaxSyncEvery int
	// SmallFiles is the files the small-files scenario makes in one
	// directory, each of zero to MaxSmallFile bytes.
	SmallFiles, MaxSmallFile int
	// OverwriteSize bounds the size of the overwrite scenario's file, which
	// takes Overwrites steps, each a write of up to MaxOverwrite bytes or a
	// truncate.
	OverwriteSize, Overwrites, MaxOverwrite int

	// ChurnDirs is the directories the churn scenario makes before it
	// churns, and ChurnOps the steps it takes, and each client of the
	// clients scenario takes.
	ChurnDirs, ChurnOps int
	// Clients is the drivers a run is given, each a client of its own,
	// which the clients scenario runs at once. The other scenarios run
	// over the first.
	Clients int
}

// maxWrite is the most bytes any one write of a run at s makes.
func (s Scale) maxWrite() int {
	return max(s.MaxWrite, s.LargeWrite, s.MaxSmallFile, s.MaxOverwrite)
}

// Small is the scale a pull request's run and a hosted runner afford: a few
// megabytes per scenario, in at most a few thousand calls.
func Small() Scale {
	return Scale{
		TreeDepth:        3,
		TreeFanout:       3,
		MaxFilesPerDir:   4,
		MaxWritesPerFile: 4,
		MaxWrite:         16 << 10,
		MaxHole:          8 << 10,

		LargeFiles:   2,
		MaxLargeFile: 4 << 20,
		LargeWrite:   256 << 10,
		MaxSyncEvery: 4,

		// More than one page of the VFS driver's listing.
		SmallFiles:   300,
		MaxSmallFile: 4 << 10,

		OverwriteSize: 1 << 20,
		Overwrites:    64,
		MaxOverwrite:  32 << 10,

		ChurnDirs: 3,
		ChurnOps:  200,
		Clients:   4,
	}
}

// Full is the scale of the nightly and manual benchmark runs on the device
// under test: up to a few gigabytes and tens of thousands of calls per
// scenario, the restart, the sum of five of them, the largest. One run of
// every scenario is sized to take a few minutes, so ten counts fit a nightly
// cell; the clients scenario, whose clients churn in one shared root, is the
// longest of them.
//
// ponytail: nothing offloads the journal yet, so everything a run writes
// stays on the journal's device, beside the journal's preallocated segments,
// until the run's directory is removed; the sizes keep the largest run well
// below the dedicated host's data drive. Raise them once the offload part
// composes and a run's data leaves the device as it would in production.
func Full() Scale {
	return Scale{
		TreeDepth:        4,
		TreeFanout:       4,
		MaxFilesPerDir:   16,
		MaxWritesPerFile: 8,
		MaxWrite:         64 << 10,
		MaxHole:          32 << 10,

		LargeFiles:   4,
		MaxLargeFile: 512 << 20,
		LargeWrite:   1 << 20,
		MaxSyncEvery: 64,

		SmallFiles:   2000,
		MaxSmallFile: 4 << 10,

		OverwriteSize: 64 << 20,
		Overwrites:    4096,
		MaxOverwrite:  256 << 10,

		ChurnDirs: 16,
		ChurnOps:  2000,
		Clients:   8,
	}
}
