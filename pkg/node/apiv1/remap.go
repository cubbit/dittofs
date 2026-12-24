package apiv1

// RemapIDsParams is an installation.remap-ids operation's parameters, read
// from the query of POST /installation:remap-ids: Check for the dry run,
// which writes nothing, and After, a principal as kind:id, the one a dry
// run lists after.
type RemapIDsParams struct {
	Check bool   `json:"check,omitempty"`
	After string `json:"after,omitempty"`
}

// RemapIDsReport is a completed installation.remap-ids' result: the counts
// of the whole walk, then the principals it rewrote, left held, found in a
// swap or skipped, in ID order, cut where the report would pass 64 KiB.
// Under the sssd source a dry run also lists every principal whose stored
// number names no one, and the ETag of the identity.id_source it read,
// which the run takes in If-Match. Last names the last principal a cut
// report lists; a dry run with After set to it lists on from the next.
type RemapIDsReport struct {
	Counts     RemapCounts    `json:"counts"`
	Rewrites   []RemapRewrite `json:"rewrites,omitempty"`
	Held       []RemapHeld    `json:"held,omitempty"`
	Swaps      []RemapSwap    `json:"swaps,omitempty"`
	Skipped    []RemapSkipped `json:"skipped,omitempty"`
	NamesNoOne []RemapNoOne   `json:"names_no_one,omitempty"`
	ETag       string         `json:"etag,omitempty"`
	Last       string         `json:"last,omitempty"`
}

// RemapCounts is how many principals the walk rewrote (or, in a dry run,
// would rewrite), left held, found in swaps, skipped, and found holding a
// number that names no one.
type RemapCounts struct {
	Rewritten  int `json:"rewritten"`
	Held       int `json:"held"`
	Swaps      int `json:"swaps"`
	Skipped    int `json:"skipped"`
	NamesNoOne int `json:"names_no_one"`
}

// RemapRewrite is a principal's number moved from Old to New: its ID, its
// kind, user or group, and the number's scheme, uid or gid.
type RemapRewrite struct {
	Principal string `json:"principal"`
	Kind      string `json:"kind"`
	Scheme    string `json:"scheme"`
	Old       uint32 `json:"old"`
	New       uint32 `json:"new"`
}

// RemapHeld is a principal left at its number because Want, the number its
// source gives it, is held: by the principal Holder names, or reserved
// (0, 65534 or 4294967295) when Holder is empty.
type RemapHeld struct {
	Principal string `json:"principal"`
	Kind      string `json:"kind"`
	Scheme    string `json:"scheme"`
	Want      uint32 `json:"want"`
	Holder    string `json:"holder,omitempty"`
}

// RemapSwap is two principals each needing the other's number, ANumber A's
// and BNumber B's, left as they are for the operator to swap through a third
// number.
type RemapSwap struct {
	A       string `json:"a"`
	B       string `json:"b"`
	Scheme  string `json:"scheme"`
	ANumber uint32 `json:"a_number"`
	BNumber uint32 `json:"b_number"`
}

// RemapSkipped is a directory principal the attributes source gives no
// number, Reason saying why: its entry is gone, or holds none. It keeps
// Number.
type RemapSkipped struct {
	Principal string `json:"principal"`
	Kind      string `json:"kind"`
	Number    uint32 `json:"number"`
	Reason    string `json:"reason"`
}

// RemapNoOne is a principal whose stored Number, in Scheme, names no one
// under the sssd source.
type RemapNoOne struct {
	Principal string `json:"principal"`
	Kind      string `json:"kind"`
	Scheme    string `json:"scheme"`
	Number    uint32 `json:"number"`
}
