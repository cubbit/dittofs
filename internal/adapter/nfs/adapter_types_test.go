package nfs

// The bodies BenchmarkAdapter sends and reads, declared from RFC 1813 and RFC
// 8881 beside row_types_test.go's, whose go:generate line writes the codec of
// both files into row_gen_test.go. As there, each reply is its status's
// union: the success arm, every other status void, so a refused reply decodes
// its status alone. An optional the null service always fills is declared as
// the union on its bool rather than as a pointer, and a COMPOUND's results are
// read one resop4 at a time, so reading a reply allocates nothing on the
// client's side.
//
// Each bound a tag spells out is the spec's or the cases': a handle's 64 bytes
// is NFS3_FHSIZE and its 128 NFS4_FHSIZE, an owner's 1024 NFS4_OPAQUE_LIMIT,
// data's 1 MiB the largest READ or WRITE a case sends, a COMPOUND's 8
// operations fewOps, the ca_maxoperations its session asks, and a name's 255,
// a tag's 1024 and a list's one or 4096 more than any a case sends or reads.
// A bound too low fails TestEachAdapterCaseAnswersOK on its decode.

// object3Args is GETATTR3args: one handle.
type object3Args struct {
	Object []byte `xdr:"max=64"`
}

// diropargs3 is diropargs3, which LOOKUP3args and REMOVE3args are.
type diropargs3 struct {
	Dir  []byte `xdr:"max=64"`
	Name []byte `xdr:"max=255"`
}

// access3Args is ACCESS3args.
type access3Args struct {
	Object []byte `xdr:"max=64"`
	Access uint32
}

// mode3, id3 and size3 are set_mode3's, set_uid3's and set_gid3's, and
// set_size3's TRUE arms.
type mode3 struct {
	Mode uint32
}

type id3 struct {
	ID uint32
}

type size3 struct {
	Size uint64
}

// setTime3 is set_atime and set_mtime: DONT_CHANGE, SET_TO_SERVER_TIME, or
// SET_TO_CLIENT_TIME and the time.
type setTime3 struct {
	How  uint32   `xdr:"union"`
	_    struct{} `xdr:"case=0"`
	_    struct{} `xdr:"case=1"`
	Time nfstime3 `xdr:"case=2"`
}

// sattr3 is sattr3 (RFC 1813 section 2.6).
type sattr3 struct {
	Mode     *mode3
	UID, GID *id3
	Size     *size3
	Atime    setTime3
	Mtime    setTime3
}

// setattr3Args is SETATTR3args: the guard's check and its ctime as one
// optional.
type setattr3Args struct {
	Object []byte `xdr:"max=64"`
	Attrs  sattr3
	Guard  *nfstime3
}

// read3Args is READ3args.
type read3Args struct {
	File   []byte `xdr:"max=64"`
	Offset uint64
	Count  uint32
}

// createhow3 is createhow3: UNCHECKED's and GUARDED's attributes, or
// EXCLUSIVE's verifier.
type createhow3 struct {
	Mode      uint32  `xdr:"union"`
	Unchecked sattr3  `xdr:"case=0"`
	Guarded   sattr3  `xdr:"case=1"`
	Verf      [8]byte `xdr:"case=2"`
}

// create3Args is CREATE3args.
type create3Args struct {
	Where diropargs3
	How   createhow3
}

// rename3Args is RENAME3args.
type rename3Args struct {
	From, To diropargs3
}

// readdirplus3Args is READDIRPLUS3args.
type readdirplus3Args struct {
	Dir                []byte `xdr:"max=64"`
	Cookie             uint64
	Verf               [8]byte
	Dircount, Maxcount uint32
}

// commit3Args is COMMIT3args.
type commit3Args struct {
	File   []byte `xdr:"max=64"`
	Offset uint64
	Count  uint32
}

// wcc3Reply is SETATTR3res and REMOVE3res, whose success is the object's or
// the directory's wcc_data.
type wcc3Reply struct {
	Status uint32   `xdr:"union"`
	OK     wccData  `xdr:"case=0"`
	_      struct{} `xdr:"default"`
}

// lookup3Reply is LOOKUP3res.
type lookup3Reply struct {
	Status uint32    `xdr:"union"`
	OK     lookup3OK `xdr:"case=0"`
	_      struct{}  `xdr:"default"`
}

// lookup3OK is LOOKUP3resok.
type lookup3OK struct {
	Object   []byte `xdr:"max=64"`
	Attrs    *fattr3
	DirAttrs *fattr3
}

// access3Reply is ACCESS3res.
type access3Reply struct {
	Status uint32    `xdr:"union"`
	OK     access3OK `xdr:"case=0"`
	_      struct{}  `xdr:"default"`
}

// access3OK is ACCESS3resok.
type access3OK struct {
	Attrs  *fattr3
	Access uint32
}

// postOpFH3 is post_op_fh3, the union on handle_follows.
type postOpFH3 struct {
	Follows uint32   `xdr:"union"`
	_       struct{} `xdr:"case=0"`
	Handle  []byte   `xdr:"case=1,max=64"`
}

// create3Reply is CREATE3res.
type create3Reply struct {
	Status uint32    `xdr:"union"`
	OK     create3OK `xdr:"case=0"`
	_      struct{}  `xdr:"default"`
}

// create3OK is CREATE3resok.
type create3OK struct {
	Object postOpFH3
	Attrs  *fattr3
	DirWcc wccData
}

// rename3Reply is RENAME3res.
type rename3Reply struct {
	Status uint32    `xdr:"union"`
	OK     rename3OK `xdr:"case=0"`
	_      struct{}  `xdr:"default"`
}

// rename3OK is RENAME3resok: both directories' wcc_data.
type rename3OK struct {
	FromWcc, ToWcc wccData
}

// readdirplus3Reply is READDIRPLUS3res.
type readdirplus3Reply struct {
	Status uint32         `xdr:"union"`
	OK     readdirplus3OK `xdr:"case=0"`
	_      struct{}       `xdr:"default"`
}

// readdirplus3OK is READDIRPLUS3resok: the directory's attributes, the
// cookie verifier, the entries and whether they reach the end.
type readdirplus3OK struct {
	DirAttrs *fattr3
	Verf     [8]byte
	Entries  []entryplus3 `xdr:"list,max=4096"`
	EOF      bool
}

// entryplus3 is entryplus3 but for its link, which the list's encoding is.
type entryplus3 struct {
	FileID uint64
	Name   []byte `xdr:"max=255"`
	Cookie uint64
	Attrs  *fattr3
	Handle postOpFH3
}

// commit3Reply is COMMIT3res.
type commit3Reply struct {
	Status uint32    `xdr:"union"`
	OK     commit3OK `xdr:"case=0"`
	_      struct{}  `xdr:"default"`
}

// commit3OK is COMMIT3resok.
type commit3OK struct {
	FileWcc wccData
	Verf    [8]byte
}

// compound4Args is COMPOUND4args (RFC 8881 section 16.2.1).
type compound4Args struct {
	Tag   []byte `xdr:"max=1024"`
	Minor uint32
	Ops   []argop4 `xdr:"max=8"`
}

// argop4 is nfs_argop4 for the operations the benchmark sends, each arm the
// arguments of the operation its code names.
type argop4 struct {
	Op            uint32             `xdr:"union"`
	Commit        commit4Args        `xdr:"case=5"`
	GetAttr       getattr4Args       `xdr:"case=9"`
	_             struct{}           `xdr:"case=10"` // GETFH
	Lookup        component4Args     `xdr:"case=15"`
	PutFH         putfh4Args         `xdr:"case=22"`
	Read          read4Args          `xdr:"case=25"`
	Remove        component4Args     `xdr:"case=28"`
	Rename        rename4Args        `xdr:"case=29"`
	_             struct{}           `xdr:"case=32"` // SAVEFH
	SetAttr       setattr4Args       `xdr:"case=34"`
	Write         write4Args         `xdr:"case=38"`
	ExchangeID    exchangeID4Args    `xdr:"case=42"`
	CreateSession createSession4Args `xdr:"case=43"`
	Sequence      sequence4Args      `xdr:"case=53"`
}

// sequence4Args is SEQUENCE4args.
type sequence4Args struct {
	SessionID                       [16]byte
	SequenceID, SlotID, HighestSlot uint32
	CacheThis                       bool
}

// putfh4Args is PUTFH4args.
type putfh4Args struct {
	Object []byte `xdr:"max=128"`
}

// getattr4Args is GETATTR4args: the attributes asked.
type getattr4Args struct {
	Request [2]uint32 `xdr:"bitmap,max=2"`
}

// component4Args is LOOKUP4args and REMOVE4args: one name.
type component4Args struct {
	Name []byte `xdr:"max=255"`
}

// rename4Args is RENAME4args.
type rename4Args struct {
	OldName []byte `xdr:"max=255"`
	NewName []byte `xdr:"max=255"`
}

// stateid4 is stateid4 (RFC 8881 section 3.3.12).
type stateid4 struct {
	Seqid uint32
	Other [12]byte
}

// setattr4Args is SETATTR4args setting the mode alone.
type setattr4Args struct {
	Stateid stateid4
	Attrs   modeAttr4
}

// modeAttr4 is an fattr4 holding FATTR4_MODE alone.
type modeAttr4 struct {
	Mask     [2]uint32 `xdr:"bitmap,max=2"`
	Mode     uint32    `xdr:"attr=33"`
	Unserved bool      `xdr:"unserved"`
}

// read4Args is READ4args.
type read4Args struct {
	Stateid stateid4
	Offset  uint64
	Count   uint32
}

// write4Args is WRITE4args.
type write4Args struct {
	Stateid stateid4
	Offset  uint64
	Stable  uint32
	Data    []byte `xdr:"max=1048576"`
}

// commit4Args is COMMIT4args.
type commit4Args struct {
	Offset uint64
	Count  uint32
}

// exchangeID4Args is EXCHANGE_ID4args (RFC 8881 section 18.35.1): the
// client_owner4's verifier and owner, the flags, the state protection and
// the implementation ID.
type exchangeID4Args struct {
	Verifier     [8]byte
	Owner        []byte `xdr:"max=1024"`
	Flags        uint32
	StateProtect sp4None
	ImplID       []implID4 `xdr:"max=1"`
}

// sp4None is state_protect4_a of SP4_NONE, the one arm the benchmark sends.
type sp4None struct {
	How uint32   `xdr:"union"`
	_   struct{} `xdr:"case=0"`
}

// implID4 is nfs_impl_id4.
type implID4 struct {
	Domain []byte `xdr:"max=1024"`
	Name   []byte `xdr:"max=1024"`
	Date   nfstime4
}

// nfstime4 is nfstime4.
type nfstime4 struct {
	Seconds  int64
	Nseconds uint32
}

// createSession4Args is CREATE_SESSION4args (RFC 8881 section 18.36.1).
type createSession4Args struct {
	ClientID   uint64
	Sequence   uint32
	Flags      uint32
	Fore, Back channelAttrs4
	Program    uint32
	SecParms   []cbSecParms4 `xdr:"max=1"`
}

// channelAttrs4 is channel_attrs4.
type channelAttrs4 struct {
	HeaderPad, MaxRequest, MaxResponse, MaxCached, MaxOps, MaxReqs uint32
	RDMAIRD                                                        []uint32 `xdr:"max=1"`
}

// cbSecParms4 is callback_sec_parms4 of AUTH_NONE, the one arm the benchmark
// sends.
type cbSecParms4 struct {
	Flavour uint32   `xdr:"union"`
	_       struct{} `xdr:"case=0"`
}

// compound4Head is COMPOUND4res up to its results: the status, the tag and the
// results' count, each result after it read as a resop4.
type compound4Head struct {
	Status uint32
	Tag    []byte `xdr:"max=1024"`
	Count  uint32
}

// resop4 is nfs_resop4 for the operations the benchmark sends.
type resop4 struct {
	Op       uint32       `xdr:"union"`
	Commit   commit4Res   `xdr:"case=5"`
	GetAttr  getattr4Res  `xdr:"case=9"`
	GetFH    getfh4Res    `xdr:"case=10"`
	Lookup   status4      `xdr:"case=15"`
	PutFH    status4      `xdr:"case=22"`
	Read     read4Res     `xdr:"case=25"`
	Remove   remove4Res   `xdr:"case=28"`
	Rename   rename4Res   `xdr:"case=29"`
	SaveFH   status4      `xdr:"case=32"`
	SetAttr  setattr4Res  `xdr:"case=34"`
	Write    write4Res    `xdr:"case=38"`
	Sequence sequence4Res `xdr:"case=53"`
}

// status4 is the result of an operation that returns its status alone:
// LOOKUP4res, PUTFH4res and SAVEFH4res.
type status4 struct {
	Status uint32
}

// sequence4Res is SEQUENCE4res.
type sequence4Res struct {
	Status uint32      `xdr:"union"`
	OK     sequence4OK `xdr:"case=0"`
	_      struct{}    `xdr:"default"`
}

// sequence4OK is SEQUENCE4resok.
type sequence4OK struct {
	SessionID                                                   [16]byte
	SequenceID, SlotID, HighestSlot, TargetHighest, StatusFlags uint32
}

// getattr4Res is GETATTR4res.
type getattr4Res struct {
	Status uint32        `xdr:"union"`
	OK     getattr4Attrs `xdr:"case=0"`
	_      struct{}      `xdr:"default"`
}

// getattr4Attrs is the fattr4 of the attributes the GETATTR case asks, which
// a stat reads: a reply holding any other is decoded Unserved.
type getattr4Attrs struct {
	Mask     [2]uint32 `xdr:"bitmap,max=2"`
	Type     uint32    `xdr:"attr=1"`
	Change   uint64    `xdr:"attr=3"`
	Size     uint64    `xdr:"attr=4"`
	FileID   uint64    `xdr:"attr=20"`
	Mode     uint32    `xdr:"attr=33"`
	Numlinks uint32    `xdr:"attr=35"`
	Modify   nfstime4  `xdr:"attr=53"`
	Unserved bool      `xdr:"unserved"`
}

// getfh4Res is GETFH4res.
type getfh4Res struct {
	Status uint32   `xdr:"union"`
	OK     getfh4OK `xdr:"case=0"`
	_      struct{} `xdr:"default"`
}

// getfh4OK is GETFH4resok.
type getfh4OK struct {
	Object []byte `xdr:"max=128"`
}

// read4Res is READ4res.
type read4Res struct {
	Status uint32   `xdr:"union"`
	OK     read4OK  `xdr:"case=0"`
	_      struct{} `xdr:"default"`
}

// read4OK is READ4resok.
type read4OK struct {
	EOF  bool
	Data []byte `xdr:"max=1048576"`
}

// cinfo4 is change_info4.
type cinfo4 struct {
	Atomic        bool
	Before, After uint64
}

// remove4Res is REMOVE4res.
type remove4Res struct {
	Status uint32   `xdr:"union"`
	OK     cinfo4   `xdr:"case=0"`
	_      struct{} `xdr:"default"`
}

// rename4Res is RENAME4res.
type rename4Res struct {
	Status uint32    `xdr:"union"`
	OK     rename4OK `xdr:"case=0"`
	_      struct{}  `xdr:"default"`
}

// rename4OK is RENAME4resok: the source and the target directory's change.
type rename4OK struct {
	Source, Target cinfo4
}

// setattr4Res is SETATTR4res: its status and, in either arm, the attributes
// set.
type setattr4Res struct {
	Status   uint32
	Attrsset [2]uint32 `xdr:"bitmap,max=8"`
}

// write4Res is WRITE4res.
type write4Res struct {
	Status uint32   `xdr:"union"`
	OK     write4OK `xdr:"case=0"`
	_      struct{} `xdr:"default"`
}

// write4OK is WRITE4resok.
type write4OK struct {
	Count     uint32
	Committed uint32
	Verf      [8]byte
}

// commit4Res is COMMIT4res.
type commit4Res struct {
	Status uint32    `xdr:"union"`
	OK     commit4OK `xdr:"case=0"`
	_      struct{}  `xdr:"default"`
}

// commit4OK is COMMIT4resok.
type commit4OK struct {
	Verf [8]byte
}
