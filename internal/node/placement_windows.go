package node

// deviceOf reports that the filesystem holding path is not read here.
//
// decision: on Windows the start does not check whether the metadata store
// shares a volume with a journal, and starts: refusing every start it cannot
// judge would refuse the ones that are placed apart too, and the store's own
// free-space floor still answers no space before Badger's log fills. Read the
// volume from GetVolumePathName once a node is run on Windows.
func deviceOf(string) (dev uint64, ok bool, err error) { return 0, false, nil }
