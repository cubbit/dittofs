"""Plants one bug at a time in a security query; each has to make a test fail."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
M = [
 ('one right asked of every set', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('setClass{run: setting.security}', 'setClass{right: 0x40000, run: setting.security}')]),
 ('the two limits swapped', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('quotaLimit(quota.Soft.Bytes), quotaLimit(quota.Hard.Bytes)', 'quotaLimit(quota.Hard.Bytes), quotaLimit(quota.Soft.Bytes)')]),
 ('no limit sent as a full disk', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('\t\treturn noQuotaLimit\n\t}\n\treturn uint64(limit)', '\t\treturn 0\n\t}\n\treturn uint64(limit)')]),
 ('files counted for bytes', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('uint64(max(usage.Bytes, 0))', 'uint64(max(usage.Files, 0))')]),
 ('one unknown SID failing the list', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('if errors.Is(err, vfs.ErrUnknownPrincipal) {', 'if false {')]),
 ('a principal with no quota failing the list', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('\tif err != nil && !errors.Is(err, vfs.ErrInvalid) { // which it answers of one that can be given none\n\t\treturn entry, err\n\t}\n', '\tif err != nil {\n\t\treturn entry, err\n\t}\n')]),
 ('a principal with no quota answered zeros', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('\tif err != nil && !errors.Is(err, vfs.ErrInvalid) { // which it answers of one that can be given none\n\t\treturn entry, err\n\t}\n', '\tif errors.Is(err, vfs.ErrInvalid) {\n\t\treturn entry, nil\n\t}\n\tif err != nil {\n\t\treturn entry, err\n\t}\n')]),
 ('a quota the caller may not read answered as none', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('\tif err != nil && !errors.Is(err, vfs.ErrInvalid) { // which it answers of one that can be given none\n\t\treturn entry, err\n\t}\n', '')]),
 ('a failed lookup answered as nobody', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('if errors.Is(err, vfs.ErrUnknownPrincipal) {', 'if err != nil {')]),
 ("the entry's SID left out", 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('entry := wire.QuotaEntry{SID: sid}', 'entry := wire.QuotaEntry{}')]),
 ("an entry cut at the buffer's end", 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('length > int(q.req.OutputBufferLength)', 'start > int(q.req.OutputBufferLength)')]),
 ('the padding between entries not counted', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('start := (length + quotaAlign - 1) &^ (quotaAlign - 1)', 'start := length')]),
 ('a padding after the last counted', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('length > int(q.req.OutputBufferLength)', '(length+quotaAlign-1)&^(quotaAlign-1) > int(q.req.OutputBufferLength)')]),
 ('a principal past the buffer looked up', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('{\n\t\t\tbreak\n', '{\n\t\t\t_, _ = q.quota(ctx, named.SID)\n\t\t\tbreak\n')]),
 ('every principal looked up for one alone', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('if ask.ReturnSingle != 0 {', 'if false {')]),
 ('a list of nobody answered success', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('return nil, errNoMoreQuotas', 'return &wire.FileQuotaInformation{}, nil')]),
 ('a buffer that takes none answered success', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('if len(out.Quotas) == 0 {', 'if false {')]),
 ('a list of any length', 'internal/adapter/smb/wire/codec_gen.go', './internal/adapter/smb/ops/', [('d.Most(Links(region, 4, 8), 1024)', 'Links(region, 4, 8)')]),
 ('a list of that length refused', 'internal/adapter/smb/wire/codec_gen.go', './internal/adapter/smb/ops/', [('d.Most(Links(region, 4, 8), 1024)', 'd.Most(Links(region, 4, 8), 1023)')]),
 ('a list that is none taken as far as it goes', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('\t\t_, err = list.DecodeWire(ask.SIDs, q.v)\n', '\t\t_, _ = list.DecodeWire(ask.SIDs, q.v)\n')]),
 ("a SID that is none answered as nobody's", 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('return entry, fmt.Errorf("%w: a principal of a query for quotas: %v", core.ErrDecode, err)', 'return entry, nil')]),
 ('nobody listed answered as attributes run out', 'internal/adapter/smb/ops/errors.go', './internal/adapter/smb/ops/', [('{Err: errNoMoreQuotas, Status: wire.StatusNoMoreEntries}', '{Err: errNoMoreQuotas, Status: wire.StatusNoMoreEAs}')]),
 ('a small buffer answered as a wrong length', 'internal/adapter/smb/ops/errors.go', './internal/adapter/smb/ops/', [('{Err: errQuotaRoom, Status: wire.StatusBufferTooSmall}', '{Err: errQuotaRoom, Status: wire.StatusInfoLengthMismatch}')]),
 ('a quota query not served', 'internal/adapter/smb/ops/queryinfo.go', './internal/adapter/smb/ops/', [('\tcase infoQuota:\n\t\treturn quotaQuery, nil\n', '')]),
 ('a quota list looked up for the caller', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('lookup.Identity = vfs.Identity{}', '_ = vfs.Identity{}')]),
 ('a quota read for nobody', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('q.vfs.Quota(ctx, q.call, ', 'q.vfs.Quota(ctx, lookup, ')]),
 ("a guest answered a list as a user is", 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('if q.call.Identity.Proof < vfs.ProofSecret {', 'if false {')]),
 ('a volume that enforces no quota', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [(', FileSystemControlFlags: quotasEnforced,', ',')]),
 ('a volume whose default is a full disk', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('DefaultQuotaThreshold: noQuotaLimit, DefaultQuotaLimit: noQuotaLimit, ', '')]),
 ('the bytes past a SID taken for its own', 'internal/adapter/translate/descriptoracl.go', './internal/adapter/translate/', [('n != len(b) {', 'n > len(b) {')]),
 ("a query's flag read from its next byte", 'internal/adapter/smb/wire/codec_gen.go', './internal/adapter/smb/wire/', [('\tx.ReturnSingle = d.Uint8()\n\td.Skip(1)\n', '\td.Skip(1)\n\tx.ReturnSingle = d.Uint8()\n')]),
 ("a quota's use and threshold swapped on the wire", 'internal/adapter/smb/wire/codec_gen.go', './internal/adapter/smb/wire/', [('\te.Uint64(x.QuotaUsed)\n\te.Uint64(x.QuotaThreshold)\n', '\te.Uint64(x.QuotaThreshold)\n\te.Uint64(x.QuotaUsed)\n')]),
 ('the inherited mark kept without the request', 'internal/adapter/translate/descriptoracl.go', './internal/adapter/smb/ops/', [('control&c.autoInherited != 0 && control&c.autoInheritReq != 0', 'control&c.autoInherited != 0')]),
 ('no list stored as the empty one', 'internal/adapter/translate/descriptoracl.go', './internal/adapter/smb/ops/', [('return []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.EntryRights, Who: vfs.Everyone}}, nil', 'return nil, nil')]),
 ('the privilege of every open', 'internal/adapter/translate/access.go', './internal/adapter/smb/ops/', [('r.Backup = options&optBackupIntent != 0', 'r.Backup = true')]),
 ('the intent dropped', 'internal/adapter/translate/access.go', './internal/adapter/smb/ops/', [('r.Backup = options&optBackupIntent != 0', 'r.Backup = false')]),
 ('a quota query held to its session\'s lookups', 'internal/adapter/smb/ops/queryinfo_quota.go', './internal/adapter/smb/ops/', [('q.vfs.Find(ctx, lookup, vfs.Spelling{Scheme: vfs.SchemeSID, SID: s})', 'sidNames{q.vfs, lookup, q.s.Session.Lookups}.PrincipalBySID(ctx, s)')]),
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
