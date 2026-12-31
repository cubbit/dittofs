package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// queryDirectoryRequest is MS-SMB2 2.2.33's QUERY_DIRECTORY request. Its reply
// has QUERY_INFO's layout (2.2.34), so queryInfoResponse is that too. Its
// FileIndex is not read, nor is the flag that names it, as Windows ignores both:
// no entry has a fixed place in its directory.
type queryDirectoryRequest struct {
	_                  uint16 `smb2:"size=33,empty"`
	Class              uint8
	Flags              uint8
	_                  uint32 // FileIndex
	Persistent         uint64
	Volatile           uint64
	_                  uint16 `smb2:"name=FileNameOffset"`
	_                  uint16 `smb2:"name=FileNameLength"`
	OutputBufferLength uint32
	Pattern            string `smb2:"offset=FileNameOffset,len=FileNameLength,max=65534,utf16"`
}

// The Flags of a QUERY_DIRECTORY the server reads.
const (
	flagRestartScans = 0x01
	flagSingleEntry  = 0x02
	flagReopen       = 0x10
)

// What a QUERY_DIRECTORY that lists nothing is answered: the first of its open,
// and any later one (MS-FSA 2.1.5.6.3).
var (
	errNoSuchFile  = errors.New("smb: no file matches the search pattern")
	errNoMoreFiles = errors.New("smb: every file that matches the search pattern was listed")
)

// listed is an entry of a directory as its classes tell of it.
type listed struct {
	translate.FileInfo
	name   string
	tag    uint32 // its reparse tag, 0 for a file that is no reparse point
	number uint64
	id     [16]byte
}

// dirClass is how QUERY_DIRECTORY answers one directory information class.
type dirClass struct {
	fixed int             // the length of an entry before its name, the shortest buffer taken
	want  vfs.EntryFields // what it tells beside the name and the numbers
	list  func([]listed) information
}

// nameMost is the longest name an entry holds, 255 code units (MS-FSCC 2.1.5).
const nameMost = 255 * codeUnit

// entries is the class whose information list makes of entries, each made by of
// from what want asks for. What an entry takes before its name is what is left of
// the longest one without it.
func entries[E any, P interface {
	*E
	bounded
}](want vfs.EntryFields, of func(listed) E, list func([]E) information) dirClass {
	return dirClass{fixed: longest(P(new(E))) - nameMost, want: want, list: func(ls []listed) information {
		es := make([]E, len(ls))
		for i, l := range ls {
			es[i] = of(l)
		}
		return list(es)
	}}
}

// dirClasses is the directory information classes (MS-FSCC 2.4).
//
// decision: an entry of a file that is no reparse point has an EaSize of 0
// whatever extended attributes the file has, where Samba counts them, since that
// takes a service call for each entry of a listing. The file's own classes tell
// it, and smbtorture's smb2.dir.find fails on a file that has some, as it compares
// the two. Overturned if a client is found that goes by a listing's: the size is
// then kept with the entry, as NTFS does.
var dirClasses = map[uint8]dirClass{
	wire.FileDirectoryInfo: entries(vfs.EntryFile, func(l listed) wire.DirectoryEntry {
		return wire.DirectoryEntry{
			CreationTime: l.CreationTime, LastAccessTime: l.LastAccessTime, LastWriteTime: l.LastWriteTime, ChangeTime: l.ChangeTime,
			EndOfFile: l.EndOfFile, AllocationSize: l.AllocationSize, FileAttributes: l.Attributes, FileName: l.name,
		}
	}, func(es []wire.DirectoryEntry) information { return &wire.FileDirectoryInformation{Entries: es} }),
	wire.FileFullDirectoryInfo: entries(vfs.EntryFile, func(l listed) wire.FullDirectoryEntry {
		return wire.FullDirectoryEntry{
			CreationTime: l.CreationTime, LastAccessTime: l.LastAccessTime, LastWriteTime: l.LastWriteTime, ChangeTime: l.ChangeTime,
			EndOfFile: l.EndOfFile, AllocationSize: l.AllocationSize, FileAttributes: l.Attributes, EaSize: l.tag, FileName: l.name,
		}
	}, func(es []wire.FullDirectoryEntry) information { return &wire.FileFullDirectoryInformation{Entries: es} }),
	wire.FileBothDirectoryInfo: entries(vfs.EntryFile, func(l listed) wire.BothDirectoryEntry {
		return wire.BothDirectoryEntry{
			CreationTime: l.CreationTime, LastAccessTime: l.LastAccessTime, LastWriteTime: l.LastWriteTime, ChangeTime: l.ChangeTime,
			EndOfFile: l.EndOfFile, AllocationSize: l.AllocationSize, FileAttributes: l.Attributes, EaSize: l.tag, FileName: l.name,
		}
	}, func(es []wire.BothDirectoryEntry) information { return &wire.FileBothDirectoryInformation{Entries: es} }),
	wire.FileNamesInfo: entries(0, func(l listed) wire.NamesEntry { return wire.NamesEntry{FileName: l.name} },
		func(es []wire.NamesEntry) information { return &wire.FileNamesInformation{Entries: es} }),
	wire.FileIDBothDirectoryInfo: entries(vfs.EntryFile, func(l listed) wire.IDBothDirectoryEntry {
		return wire.IDBothDirectoryEntry{
			CreationTime: l.CreationTime, LastAccessTime: l.LastAccessTime, LastWriteTime: l.LastWriteTime, ChangeTime: l.ChangeTime,
			EndOfFile: l.EndOfFile, AllocationSize: l.AllocationSize, FileAttributes: l.Attributes, EaSize: l.tag, FileID: l.number, FileName: l.name,
		}
	}, func(es []wire.IDBothDirectoryEntry) information {
		return &wire.FileIDBothDirectoryInformation{Entries: es}
	}),
	wire.FileIDFullDirectoryInfo: entries(vfs.EntryFile, func(l listed) wire.IDFullDirectoryEntry {
		return wire.IDFullDirectoryEntry{
			CreationTime: l.CreationTime, LastAccessTime: l.LastAccessTime, LastWriteTime: l.LastWriteTime, ChangeTime: l.ChangeTime,
			EndOfFile: l.EndOfFile, AllocationSize: l.AllocationSize, FileAttributes: l.Attributes, EaSize: l.tag, FileID: l.number, FileName: l.name,
		}
	}, func(es []wire.IDFullDirectoryEntry) information {
		return &wire.FileIDFullDirectoryInformation{Entries: es}
	}),
	wire.FileIDExtdDirectoryInfo: entries(vfs.EntryFile, func(l listed) wire.IDExtdDirectoryEntry {
		return wire.IDExtdDirectoryEntry{
			CreationTime: l.CreationTime, LastAccessTime: l.LastAccessTime, LastWriteTime: l.LastWriteTime, ChangeTime: l.ChangeTime,
			EndOfFile: l.EndOfFile, AllocationSize: l.AllocationSize, FileAttributes: l.Attributes, ReparsePointTag: l.tag, FileID: l.id, FileName: l.name,
		}
	}, func(es []wire.IDExtdDirectoryEntry) information {
		return &wire.FileIDExtdDirectoryInformation{Entries: es}
	}),
}

// dirClassOf is how class is answered. One MS-SMB2 2.2.33 lists and this server
// does not answer is ErrNotSupported, and any other errInfoClass.
func dirClassOf(class uint8) (dirClass, error) {
	if c, ok := dirClasses[class]; ok {
		return c, nil
	}
	if wire.FileID64ExtdDirectoryInfo <= class && class <= wire.FileIDAllExtdBothDirectoryInfo {
		return dirClass{}, fmt.Errorf("%w: directory class %d", core.ErrNotSupported, class)
	}
	return dirClass{}, fmt.Errorf("%w: directory class %d", errInfoClass, class)
}

// queryDirectoryBound is the most a QUERY_DIRECTORY's reply takes: what the
// client does.
func queryDirectoryBound(_ *core.Request, a *queryDirectoryRequest, _ int) (int, bool) {
	return queryInfoLen + int(min(maxTransfer, a.OutputBufferLength)), true
}

// queryDirectory answers QUERY_DIRECTORY (MS-SMB2 3.3.5.18): the entries of an
// open directory that match the enumeration's pattern, from where its last query
// ended, as many whole ones as the client's buffer takes, up to mostKept. A query
// that is refused leaves the enumeration where it was.
//
// decision: a buffer that takes an entry's fixed part and not the whole of the
// first one is STATUS_INFO_LENGTH_MISMATCH, as Samba answers it. MS-FSA
// 2.1.5.6.3 cuts the name and answers STATUS_BUFFER_OVERFLOW, which MS-SMB2
// 3.3.4.4 sends as an error with no entry, so its client could not go on past
// it. Overturned if a capture of Windows shows the cut name sent.
//
// ponytail: a scan that found nothing before it was refused or outlasted its
// request starts over, so a pattern that matches nothing in a directory too large
// to read in one never ends. Keep how far it read once such a directory is seen.
func (h *Handlers) queryDirectory(ctx context.Context, r *core.Request, a queryDirectoryRequest) (queryInfoResponse, error) {
	s := r.State.(*protocol.State)
	o, err := openOf(s, wire.FileID{Persistent: a.Persistent, Volatile: a.Volatile})
	if err != nil {
		return queryInfoResponse{}, err
	}
	switch {
	case !o.Directory:
		return queryInfoResponse{}, fmt.Errorf("%w: a QUERY_DIRECTORY of a file that is no directory", core.ErrDecode)
	case a.OutputBufferLength > maxTransfer || !s.Pays(uint64(a.OutputBufferLength)):
		return queryInfoResponse{}, fmt.Errorf("%w: a QUERY_DIRECTORY of %d bytes, past MaxTransactSize or its CreditCharge", core.ErrDecode, a.OutputBufferLength)
	case o.Access&vfs.ListDirectory == 0:
		return queryInfoResponse{}, fmt.Errorf("%w: a QUERY_DIRECTORY through an open granted %#x", vfs.ErrAccess, o.Access)
	}
	c, err := dirClassOf(a.Class)
	if err != nil {
		return queryInfoResponse{}, err
	}
	room := int(a.OutputBufferLength)
	if room < c.fixed {
		return queryInfoResponse{}, fmt.Errorf("%w: %d bytes for directory class %d", errInfoRoom, room, a.Class)
	}

	scan, err := o.Listing.Begin(ctx)
	if err != nil {
		return queryInfoResponse{}, fmt.Errorf("%w: another query has the listing: %v", &vfs.Delay{Cause: vfs.DelayResources}, err)
	}
	defer func() { o.Listing.End(scan) }()
	first, next := scan.Pattern == "", scan
	if first || a.Flags&(flagRestartScans|flagReopen) != 0 {
		next = protocol.Scan{Pattern: cmp.Or(a.Pattern, scan.Pattern, "*")}
	}
	pattern, err := translate.NewPattern(next.Pattern, s.Tree.Fold)
	if err != nil {
		return queryInfoResponse{}, err
	}
	l := lister{h: h, vfs: h.VFS, call: r.Call, tree: s.Tree, dir: o.Ref.Handle, class: c, pattern: pattern}
	defer l.charge.Release()
	es, next, err := l.list(ctx, next, room, a.Flags&flagSingleEntry != 0)
	if err == nil && errors.Is(ctx.Err(), context.Canceled) {
		err = ctx.Err() // no one is sent the answer, so the enumeration stays where it was
	}
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("%w: a query out of time that found nothing: %v", &vfs.Delay{Cause: vfs.DelayResources}, err)
	}
	if err != nil {
		return queryInfoResponse{}, afterCall(s, o, err)
	}
	scan = next
	switch {
	case len(es) == 0 && first:
		return queryInfoResponse{}, errNoSuchFile
	case len(es) == 0:
		return queryInfoResponse{}, errNoMoreFiles
	}
	out := resources.Buf{B: make([]byte, 0, l.length)}
	if err = l.information(es).EncodeWire(r.Version, &out); err != nil {
		return queryInfoResponse{}, err
	}
	return queryInfoResponse{Info: out.B}, nil
}

// lister reads an open directory for one QUERY_DIRECTORY.
type lister struct {
	h       *Handlers // whose reply budget charge charges
	vfs     vfs.Service
	call    vfs.Call
	tree    *protocol.Tree
	dir     vfs.Handle
	class   dirClass
	pattern *translate.Pattern

	length int   // the answer's
	held   int64 // what its entries hold
	charge resources.Reservation
}

// entryCost is what an entry about to be read is charged: its file and its name as
// the service answers them.
//
// ponytail: it is flat, so an entry of a name past about 150 characters holds
// more, twice it at most. Read fewer at a time once listings of such names show
// in the node's memory.
const entryCost = 1 << 10

// What an entry the answer keeps is charged: for its places in the listing and in
// the answer, for its file, and for each copy of its name.
const (
	placeCost  = 256
	fileCost   = 512
	nameCopies = 3
)

// mostKept is what the entries an answer keeps are charged by the time it reads no
// more of them, though the client's buffer takes more: as much as the longest
// answer is long.
//
// decision: a listing in more answers costs its client a query each, which it sends
// after every answer until one says there is no more. Overturned by a client that
// takes room left in its buffer for the listing's end.
const mostKept = maxTransfer

// keep adds es, which the client's buffer takes, to the answer. Their files become
// its own: a page's are one block, which any of them would hold whole.
func (l *lister) keep(es []vfs.DirEntry) {
	var files []vfs.File
	if l.class.want&vfs.EntryFile != 0 {
		files = make([]vfs.File, 0, len(es))
	}
	for i, e := range es {
		l.length = l.after(l.length, e)
		l.held += int64(placeCost + nameCopies*len(e.Name))
		if e.File != nil {
			l.held += fileCost
			files = append(files, *e.File)
			es[i].File = &files[len(files)-1]
		}
	}
}

// after is where e ends in the client's buffer when the entry before it ends at end.
func (l *lister) after(end int, e vfs.DirEntry) int {
	return (end+entryAlign-1)&^(entryAlign-1) + l.class.fixed + codeUnit*len(utf16.Encode([]rune(string(e.Name))))
}

// How many entries one ReadDir is asked for: as many as the client's buffer
// could take, within these, and the least for a client that asks for one entry.
//
// ponytail: the entries of a page the buffer had no room for are read again by
// the next query. Size a page by the names' usual length if that shows in a
// profile.
const (
	leastPage = 64
	mostPage  = 1024
)

// entryAlign is what each entry but the first starts at a multiple of.
const entryAlign = align8

// list is the entries from scan on that answer a query, each under the name SMB
// shows: as many as fit in room bytes, up to mostKept, or with single the first of
// them; and how far the enumeration then is. A first entry that does not fit is
// errInfoRoom. A page that fails after others were read ends the answer with
// theirs: the next query starts at it.
func (l *lister) list(ctx context.Context, scan protocol.Scan, room int, single bool) ([]vfs.DirEntry, protocol.Scan, error) {
	most := min(max(room/l.class.fixed, leastPage), mostPage)
	if single {
		most = leastPage
	}
	var found []vfs.DirEntry
	for !scan.Done {
		p, err := l.page(ctx, scan, most)
		if err != nil && len(found) > 0 {
			break
		}
		if err != nil {
			return nil, scan, err
		}
		es := p.Entries
		if single {
			es = es[:firstRun(es)]
		}
		end := l.length
		n := translate.Fit(es, room-end, func(e vfs.DirEntry) int {
			before := end
			end = l.after(end, e)
			return end - before
		})
		l.keep(es[:n])
		found = append(found, es[:n]...)
		if n < len(p.Entries) {
			if len(found) == 0 {
				return nil, scan, fmt.Errorf("%w: %d bytes for a whole entry", errInfoRoom, room)
			}
			if n > 0 {
				scan.After = es[n-1].Cursor
			}
			break
		}
		scan.After, scan.Done = p.Next, p.EOF
		if single && n > 0 || l.held >= mostKept {
			break
		}
	}
	return found, scan, nil
}

// readDir is one page of the directory as the service answers it, charged with
// what the answer keeps already, before it is read. One with no room leaves what
// is kept charged as it was. It fails once ctx has ended, which the service need
// not notice: a pattern that matches little reads page after page.
func (l *lister) readDir(ctx context.Context, after vfs.Cursor, most int) (vfs.Page, error) {
	if err := ctx.Err(); err != nil {
		return vfs.Page{}, err
	}
	charge, err := l.h.chargeBeside(ctx, l.call, l.held+int64(most)*entryCost)
	if err != nil {
		return vfs.Page{}, err
	}
	l.charge.Release()
	l.charge = charge
	return l.vfs.ReadDir(ctx, l.call, l.dir, after, most, l.class.want)
}

// firstRun is how many of es share the first one's cursor, after which alone a
// listing resumes.
func firstRun(es []vfs.DirEntry) int {
	n := 0
	for n < len(es) && es[n].Cursor == es[0].Cursor {
		n++
	}
	return n
}

// page is the next entries of the enumeration that match its pattern, of most
// read, each under the name SMB shows, and where the page after them starts: .
// and .. first, which no directory stores.
//
// decision: a directory removed under its open holds no file, where ErrStale,
// which is what the service answers for it, would tell the client its tree is
// gone. Its attributes are still there to read, as a removed share's are not.
// Overturned if a capture of Windows shows a status of its own.
func (l *lister) page(ctx context.Context, scan protocol.Scan, most int) (p vfs.Page, err error) {
	switch {
	case !l.pattern.Wild():
		p, err = l.named(ctx, scan.Pattern)
	case scan.After < protocol.ListedDotDot:
		p, err = l.dots(ctx, scan.After)
	default:
		p, err = l.shown(l.readDir(ctx, scan.After, most))
	}
	if errors.Is(err, vfs.ErrStale) {
		if _, e := l.vfs.GetAttr(ctx, l.call, l.dir); e == nil {
			return vfs.Page{EOF: true}, nil
		}
	}
	return p, err
}

// named is the one entry name spells, a pattern with no wildcard.
func (l *lister) named(ctx context.Context, name string) (vfs.Page, error) {
	if name == "." || name == ".." {
		p, err := l.dots(ctx, 0)
		p.EOF = true
		return p, err
	}
	stored, err := translate.NameFromSMB(name, l.tree.Names, l.tree.MaxNameBytes)
	if err != nil {
		return vfs.Page{EOF: true}, nil // no file has a name that cannot be stored
	}
	e, err := l.vfs.LookupEntry(ctx, l.call, l.dir, stored, l.class.want)
	if errors.Is(err, vfs.ErrNotFound) {
		return vfs.Page{EOF: true}, nil
	}
	return l.shown(vfs.Page{Entries: []vfs.DirEntry{e}, EOF: true}, err)
}

// shown is p with the entries alone that SMB shows and the pattern matches, each
// under the name SMB shows.
func (l *lister) shown(p vfs.Page, err error) (vfs.Page, error) {
	if err != nil {
		return vfs.Page{}, err
	}
	es := make([]vfs.DirEntry, 0, len(p.Entries))
	for _, e := range p.Entries {
		if name, ok := translate.NameToSMB(e.Name, l.tree.Names); ok && l.pattern.Match(name) {
			e.Name = []byte(name)
			es = append(es, e)
		}
	}
	p.Entries = es
	return p, nil
}

// dots is . and .., those of them that come after after and match: the directory
// itself and where .. leads, the directory again at the share's root. A wildcard
// matches either as . (MS-FSA 2.1.5.6.3). A caller who may list the directory
// and not traverse it is not told of its parent (RFC 22 §12.2).
func (l *lister) dots(ctx context.Context, after vfs.Cursor) (vfs.Page, error) {
	p := vfs.Page{Next: protocol.ListedDotDot}
	matches := func(name string) bool {
		if l.pattern.Wild() {
			name = "."
		}
		return l.pattern.Match(name)
	}
	add := func(name string, at vfs.Cursor, f vfs.File) {
		p.Entries = append(p.Entries, vfs.DirEntry{Name: []byte(name), Cursor: at, Number: f.Number, Type: f.Type, File: &f})
	}
	if after < protocol.ListedDot && matches(".") {
		f, err := l.vfs.GetAttr(ctx, l.call, l.dir)
		if err != nil {
			return vfs.Page{}, err
		}
		add(".", protocol.ListedDot, f)
	}
	if matches("..") {
		_, f, err := l.vfs.Lookup(ctx, l.call, l.dir, []byte(".."))
		switch {
		case err == nil:
			add("..", protocol.ListedDotDot, f)
		case !errors.Is(err, vfs.ErrAccess):
			return vfs.Page{}, err
		}
	}
	return p, nil
}

// information is es as the class tells of them.
//
// decision: an entry whose file the caller may not read of, one who may list the
// directory and not traverse it, is listed with its name, number and type, no
// size, no time and no marker, as readdir tells them, where Samba leaves it out.
// Overturned if a client is found that takes the zeros for the file's own.
func (l *lister) information(es []vfs.DirEntry) information {
	ls := make([]listed, len(es))
	for i, e := range es {
		ls[i] = listed{name: string(e.Name), number: e.Number, id: translate.FileID128(l.tree.FileIDHigh, e.Number)}
		ls[i].Attributes = translate.TypeAttributes(e.Type)
		if e.File != nil {
			ls[i].FileInfo = translate.SMBFileInfo(*e.File)
		}
		if e.Type == vfs.TypeSymlink {
			ls[i].tag = wire.ReparseTagSymlink
		}
	}
	return l.class.list(ls)
}
