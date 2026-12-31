"""Plants one bug at a time in QUERY_DIRECTORY; each has to make a test fail."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
M = [
 ("a file's open listed", 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tcase !o.Directory:', '\tcase false:')]),
 ('a buffer past MaxTransactSize taken', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('a.OutputBufferLength > maxTransfer || ', '')]),
 ('an unpaid buffer taken', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [(' || !s.Pays(uint64(a.OutputBufferLength))', '')]),
 ('a listing with no right to list', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tcase o.Access&vfs.ListDirectory == 0:', '\tcase false:')]),
 ('a class not served taken for no class', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('if wire.FileID64ExtdDirectoryInfo <= class && class <= wire.FileIDAllExtdBothDirectoryInfo {', 'if false {')]),
 ('the first class not served taken for no class', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('wire.FileID64ExtdDirectoryInfo <= class', 'wire.FileID64ExtdDirectoryInfo < class')]),
 ('the last class not served taken for no class', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('class <= wire.FileIDAllExtdBothDirectoryInfo', 'class < wire.FileIDAllExtdBothDirectoryInfo')]),
 ('every class above taken for one not served', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [(' && class <= wire.FileIDAllExtdBothDirectoryInfo', '')]),
 ('a buffer under the fixed part let through', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif room < c.fixed {', '\tif false {')]),
 ('a restart that keeps its place', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('flagRestartScans|flagReopen', 'flagReopen')]),
 ('a reopen that keeps its place', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('flagRestartScans|flagReopen', 'flagRestartScans')]),
 ('every query takes its own pattern', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif first || a.Flags&(flagRestartScans|flagReopen) != 0 {\n\t\tnext = protocol.Scan{Pattern: cmp.Or(a.Pattern, scan.Pattern, "*")}\n\t}', '\tif first || a.Flags&(flagRestartScans|flagReopen) != 0 {\n\t\tnext = protocol.Scan{Pattern: cmp.Or(a.Pattern, scan.Pattern, "*")}\n\t} else {\n\t\tnext.Pattern, next.Done = cmp.Or(a.Pattern, scan.Pattern), false\n\t}')]),
 ('a restart with no pattern forgets the old one', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('cmp.Or(a.Pattern, scan.Pattern, "*")', 'cmp.Or(a.Pattern, "*")')]),
 ('an empty first pattern that is no star', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('cmp.Or(a.Pattern, scan.Pattern, "*")', 'cmp.Or(a.Pattern, scan.Pattern, ".")')]),
 ('the pattern compared byte by byte', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('translate.NewPattern(next.Pattern, s.Tree.Fold)', 'translate.NewPattern(next.Pattern, vfs.FoldRule(1))')]),
 ('the end told of a first query', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tcase len(es) == 0 && first:', '\tcase false:')]),
 ('no file told of a later query', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tcase len(es) == 0 && first:', '\tcase len(es) == 0:'), ('\tcase len(es) == 0:\n\t\treturn queryInfoResponse{}, errNoMoreFiles\n', '')]),
 ('a query that moves nothing on', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tscan = next\n', '')]),
 ('a failed query that moves on', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif err != nil {\n\t\treturn queryInfoResponse{}, afterCall(s, o, err)\n\t}\n\tscan = next\n', '\tscan = next\n\tif err != nil {\n\t\treturn queryInfoResponse{}, afterCall(s, o, err)\n\t}\n')]),
 ('a turn never waited for', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif err != nil {\n\t\treturn queryInfoResponse{}, fmt.Errorf("%w: another query has the listing: %v", &vfs.Delay{Cause: vfs.DelayResources}, err)\n\t}', '\tif err != nil {\n\t\treturn queryInfoResponse{}, err\n\t}')]),
 ('one entry asked for and all answered', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('a.Flags&flagSingleEntry != 0)', 'false)')]),
 ('a page let to follow the one entry', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('single && n > 0 || l.held >= mostKept', 'l.held >= mostKept')]),
 ('entries measured unpadded', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('(end+entryAlign-1)&^(entryAlign-1)', 'end')]),
 ('names measured in bytes', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('codeUnit*len(utf16.Encode([]rune(string(e.Name))))', 'codeUnit*(len(e.Name)+len(utf16.Encode(nil)))')]),
 ('names measured in characters', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('codeUnit*len(utf16.Encode([]rune(string(e.Name))))', 'codeUnit*(len([]rune(string(e.Name)))+len(utf16.Encode(nil)))')]),
 ('a first entry too long passed over', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\t\tif len(found) == 0 {\n\t\t\t\treturn nil, scan, fmt.Errorf("%w: %d bytes for a whole entry", errInfoRoom, room)\n\t\t\t}\n', '')]),
 ('the entries cut off lost', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\t\tif n > 0 {\n\t\t\t\tscan.After = es[n-1].Cursor\n\t\t\t}\n', '\t\t\tscan.After = p.Next\n')]),
 ('the entries sent sent again', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\t\tif n > 0 {\n\t\t\t\tscan.After = es[n-1].Cursor\n\t\t\t}\n', '')]),
 ('a removed directory taken for a removed share', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif errors.Is(err, vfs.ErrStale) {\n\t\tif _, e', '\tif false {\n\t\tif _, e')]),
 ('a removed share taken for a removed directory', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('l.dir); e == nil {', 'l.dir); e == nil || true {')]),
 ('a scan for one name', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tcase !l.pattern.Wild():\n\t\tp, err = l.named(ctx, scan.Pattern)\n', '')]),
 ('. and .. looked up as names', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif name == "." || name == ".." {', '\tif false {')]),
 ('a probed .. passed over', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif name == "." || name == ".." {', '\tif name == "." {')]),
 ('a name looked up as SMB spells it', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('l.vfs.LookupEntry(ctx, l.call, l.dir, stored, l.class.want)', 'l.vfs.LookupEntry(ctx, l.call, l.dir, append(stored[:0:0], name...), l.class.want)')]),
 ('a name not found refused', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif errors.Is(err, vfs.ErrNotFound) {\n\t\treturn vfs.Page{EOF: true}, nil\n\t}\n', '')]),
 ('names listed as stored', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\t\te.Name = []byte(name)\n', '')]),
 ('names SMB cannot show listed', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('name, ok := translate.NameToSMB(e.Name, l.tree.Names); ok && l.pattern.Match(name)', 'name, ok := translate.NameToSMB(e.Name, l.tree.Names); (ok || true) && l.pattern.Match(name)')]),
 ('every name answered to a pattern', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('; ok && l.pattern.Match(name) {', '; ok {')]),
 ('.. matched as itself', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\tif l.pattern.Wild() {\n\t\t\tname = "."\n\t\t}\n', '')]),
 ('. and .. of every pattern', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\treturn l.pattern.Match(name)\n', '\t\treturn l.pattern.Wild() || l.pattern.Match(name)\n')]),
 ('. answered again after itself', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('after < protocol.ListedDot && ', '')]),
 ('a parent refused to who may not traverse', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\tcase !errors.Is(err, vfs.ErrAccess):', '\t\tdefault:')]),
 ('.. told as the directory itself', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('[]byte(".."))', '[]byte("."))')]),
 ("the 128-bit id's high half left out", 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('translate.FileID128(l.tree.FileIDHigh, e.Number)', 'translate.FileID128(0, e.Number)')]),
 ("the tag in IdExtd's EaSize", 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('ReparsePointTag: l.tag', 'EaSize: l.tag')]),
 ('the reply bounded under its buffer', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('return queryInfoLen + int(min(maxTransfer, a.OutputBufferLength)), true', 'return queryInfoLen, true')]),
 ('the end answered as no file', 'internal/adapter/smb/ops/errors.go', './internal/adapter/smb/ops/', [('{Err: errNoMoreFiles, Status: wire.StatusNoMoreFiles}', '{Err: errNoMoreFiles, Status: wire.StatusNoSuchFile}')]),
 ('a directory opened as a file', 'internal/adapter/smb/ops/create_handler.go', './internal/adapter/smb/ops/', [('open.Directory, open.Symlink = res.File.IsDir(), ', 'open.Directory, open.Symlink = false, ')]),
 ('a turn anyone takes', 'internal/adapter/smb/protocol/listing.go', './internal/adapter/smb/protocol/', [('make(chan struct{}, 1)', 'make(chan struct{}, 2)')]),
 ('a place never kept', 'internal/adapter/smb/protocol/listing.go', './internal/adapter/smb/protocol/', [('\tl.scan = scan\n', '')]),
 ('a turn that outlasts its request', 'internal/adapter/smb/protocol/listing.go', './internal/adapter/smb/protocol/', [('\tcase <-ctx.Done():\n\t\treturn Scan{}, ctx.Err()\n', '')]),
 ('a listing for a file', 'internal/adapter/smb/protocol/state.go', './internal/adapter/smb/protocol/', [('\tif open.Directory {\n', '\tif true {\n')]),
 ('* that stops at the last period', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('w == anyRun || (w == dosStar && i != last):', '(w == anyRun || w == dosStar) && i != last:')]),
 ('< that goes past the last period', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('w == anyRun || (w == dosStar && i != last):', 'w == anyRun || (w == dosStar && (i != last || true)):')]),
 ('? that takes no period', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('w == dosStar || w == anyChar || ', "w == dosStar || (w == anyChar && c != '.') || ")]),
 ('> that takes a period', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [("(w == dosChar && c != '.')", 'w == dosChar')]),
 ('> that takes nothing at a period', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('(w == dosChar && (period || end))', '(w == dosChar && end)')]),
 ('> that takes nothing at the end', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('(w == dosChar && (period || end))', '(w == dosChar && period)')]),
 ('" that takes any character', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [("(w == dosDot && c == '.')", 'w == dosDot')]),
 ('" that takes nothing at the end no more', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [(' || (w == dosDot && end)', '')]),
 ('the first period taken for the last', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [("\t\tif c == '.' {\n\t\t\tlast = i\n", "\t\tif c == '.' && last < 0 {\n\t\t\tlast = i\n")]),
 ('the name not folded', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('[]rune(string(p.fold.Fold([]byte(name))))', '[]rune(name)')]),
 ('the pattern not folded', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('text: []rune(string(fold.Fold([]byte(s))))', 'text: []rune(s)')]),
 ('a name matched after another kept its places', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('\tclear(p.at)\n', '')]),
 ('a pattern that is no name taken', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('holdsReserved([]byte(literal)) || ', '')]),
 ('a slash taken', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('strings.ContainsAny(literal, "/\\x00") || ', '')]),
 ('a pattern longer than a name taken', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [(' || len(utf16.Encode([]rune(s))) > maxPattern', ' || len(utf16.Encode([]rune(s))) > 1<<30')]),
 ('a pattern measured in bytes', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('len(utf16.Encode([]rune(s))) > maxPattern', 'len(s)+len(utf16.Encode(nil)) > maxPattern')]),
 ('a pattern that is no text taken', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('!utf8.ValidString(s) || ', 'false && !utf8.ValidString(s) || ')]),
 ('a wildcard told from none by the star alone', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('strings.ContainsRune(wildcards, c) })\n', 'c == anyRun })\n')]),
 ('a list with no entry no failure', 'internal/adapter/smb/ops/queryinfo_file.go', './internal/adapter/smb/ops/', [('\t\treturn nil, errInfoNone\n', '\t\treturn &wire.FileStreamInformation{}, errInfoCut\n')]),
 ('a list with no entry answered whole', 'internal/adapter/smb/ops/queryinfo_file.go', './internal/adapter/smb/ops/', [('\t\treturn nil, errInfoNone\n', '\t\treturn &wire.FileStreamInformation{}, nil\n')]),
 ("a listing's charge kept", 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tdefer l.charge.Release()\n', '')]),
 ('no attributes asked for', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('wire.FileIDBothDirectoryInfo: entries(vfs.EntryFile,', 'wire.FileIDBothDirectoryInfo: entries(0,')]),
 ('an entry measured short', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('longest(P(new(E))) - nameMost', 'longest(P(new(E))) - nameMost - 2')]),
 ('an entry measured long', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('longest(P(new(E))) - nameMost', 'longest(P(new(E))) - nameMost + 2')]),
 ("every page given the buffer's whole room", 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('translate.Fit(es, room-end, func', 'translate.Fit(es, room, func')]),
 ('*.* held to its period', 'internal/adapter/translate/pattern.go', './internal/adapter/translate/', [('all: s == "*" || s == "*.*"', 'all: s == "*"')]),
 ('the listing of a cancelled query moved on', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif err == nil && errors.Is(ctx.Err(), context.Canceled) {', '\tif err != nil && errors.Is(ctx.Err(), context.Canceled) {')]),
 ('a query out of time answers nothing', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif err == nil && errors.Is(ctx.Err(), context.Canceled) {', '\tif err == nil && ctx.Err() != nil {')]),
 ('a page not charged', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('l.held+int64(most)*entryCost', '0*(l.held+int64(most)*entryCost)')]),
 ('the entries kept not charged', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('l.held+int64(most)*entryCost', 'int64(most)*entryCost')]),
 ('an entry kept charged without its name', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('placeCost + nameCopies*len(e.Name)', 'placeCost + 0*nameCopies*len(e.Name)')]),
 ('an entry kept charged without its file', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\t\tl.held += fileCost\n', '\t\t\tl.held += 0 * fileCost\n')]),
 ('every entry kept charged for a file', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\tif e.File != nil {\n\t\t\tl.held += fileCost\n', '\t\tif true {\n\t\t\tl.held += fileCost\n')]),
 ('a query past its end that reads on', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif err := ctx.Err(); err != nil {\n\t\treturn vfs.Page{}, err\n\t}\n\tcharge, err', '\tcharge, err')]),
 ("a query out of time answered its context's end", 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif errors.Is(err, context.DeadlineExceeded) {\n', '\tif false {\n')]),
 ('a cancelled query answered as one with no room', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif errors.Is(err, context.DeadlineExceeded) {\n', '\tif err != nil {\n')]),
 ('a page charged after it is read', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tcharge, err := l.h.chargeBeside(ctx, l.call, l.held+int64(most)*entryCost)\n\tif err != nil {\n\t\treturn vfs.Page{}, err\n\t}\n\tl.charge.Release()\n\tl.charge = charge\n\treturn l.vfs.ReadDir(ctx, l.call, l.dir, after, most, l.class.want)\n', '\tp, err := l.vfs.ReadDir(ctx, l.call, l.dir, after, most, l.class.want)\n\tif err != nil {\n\t\treturn p, err\n\t}\n\tcharge, err := l.h.chargeBeside(ctx, l.call, l.held+int64(most)*entryCost)\n\tl.charge.Release()\n\tl.charge = charge\n\treturn p, err\n')]),
 ("a page's charge added to the last's", 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tl.charge.Release()\n\tl.charge = charge\n', '\tl.charge = charge\n')]),
 ('a page that fails later fails the query', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\tif err != nil && len(found) > 0 {\n', '\t\tif false {\n')]),
 ('a first page that fails answers nothing', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\tif err != nil && len(found) > 0 {\n', '\t\tif err != nil {\n')]),
 ("one entry read as a whole buffer's", 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\tif single {\n\t\tmost = leastPage\n', '\tif false {\n\t\tmost = leastPage\n')]),
 ('a file not told of called NORMAL', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('ls[i].Attributes = translate.TypeAttributes(e.Type)', 'ls[i].Attributes = translate.SMBFileInfo(vfs.File{Type: e.Type}).Attributes')]),
 ('a file not told of has no type', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\tls[i].Attributes = translate.TypeAttributes(e.Type)\n', '')]),
 ('a symlink not told of has no tag', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\tif e.Type == vfs.TypeSymlink {\n', '\t\tif e.File != nil && e.Type == vfs.TypeSymlink {\n')]),
 ("a symlink's tag left out", 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('ls[i].tag = wire.ReparseTagSymlink', '_ = i')]),
 ('a listed entry with no type', 'internal/vfs/names.go', './internal/vfs/', [(', Number: l.Entry.Number, Type: l.Entry.Type}', ', Number: l.Entry.Number}')]),
 ('a listed symlink with its target', 'internal/vfs/names.go', './internal/vfs/', [('\t\t\tl.File.Target = nil // which GetAttr of the link tells, not a listing\n', '')]),
 ('a mount with no type', 'internal/vfs/pseudo.go', './internal/vfs/', [(', Type: vfs.TypeDirectory}', '}')]),
 ('one of the entries under a cursor told', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('es = es[:firstRun(es)]', 'es = es[:min(1, firstRun(es))]')]),
 ('a page held with an entry kept of it', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('es[i].File = &files[len(files)-1]', '_ = es[i]')]),
 ('an answer that ends with its buffer alone', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('single && n > 0 || l.held >= mostKept', 'single && n > 0')]),
 ('an answer that keeps half as much', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('const mostKept = maxTransfer\n', 'const mostKept = maxTransfer / 2\n')]),
 ('an answer that keeps twice as much', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('const mostKept = maxTransfer\n', 'const mostKept = maxTransfer * 2\n')]),
 ('an answer that ends at mostKept and skips a page', 'internal/adapter/smb/ops/querydir.go', './internal/adapter/smb/ops/', [('\t\tif single && n > 0 || l.held >= mostKept {\n', '\t\tif l.held >= mostKept {\n\t\t\tscan.Done = true\n\t\t}\n\t\tif single && n > 0 || l.held >= mostKept {\n')]),
]
M = [m for m in M if any(o in m[0] for o in os.environ.get("ONLY", "").split("|"))]
D = tempfile.mkdtemp()
def run(i):
    name, f, pkg, pairs = M[i]
    s = open(f).read()
    for old, new in pairs:
        if s.count(old) != 1: return name, "NOT APPLIED (%d matches)" % s.count(old), ""
        s = s.replace(old, new)
    g = os.path.join(D, "%d.go" % i); open(g, "w").write(s)
    o = os.path.join(D, "%d.json" % i); json.dump({"Replace": {os.path.abspath(f): g}}, open(o, "w"))
    p = subprocess.run(["go", "test", "-count=1", "-timeout=12m", "-vet=off", "-overlay", o, pkg], capture_output=True, text=True)
    t = p.stdout + p.stderr
    if p.returncode == 0: return name, "SURVIVED", ""
    if "build failed" in t: return name, "DOES NOT BUILD", "\n".join(t.splitlines()[:6])
    return name, "caught", (re.findall(r"--- FAIL: \S+", t) or re.findall(r"panic: .*", t) or ["?"])[0]
clean = subprocess.run(["go", "test", "-count=1", "-timeout=12m", "-vet=off", *sorted({m[2] for m in M})], capture_output=True, text=True)
if clean.returncode: # a test that fails with nothing planted "catches" every bug
    print("NOTHING PLANTED, AND RED:\n" + "\n".join(l for l in clean.stdout.splitlines() if "FAIL" in l or "_test.go:" in l)); sys.exit(1)
bad = 0
with ThreadPoolExecutor(8) as ex:
    for name, r, why in ex.map(run, range(len(M))):
        print("== %-48s %s  %s" % (name, r, why)); bad += r != "caught"
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
