"""Plants one bug at a time in a security query; each has to make a test fail."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
M = [
 ('every part the descriptor holds set', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('translate.ACLFromDescriptor(ctx, c.info, securityParts(c.named), sidNames{c.vfs, c.call, c.s.Session.Lookups})', 'translate.NewFileFromDescriptor(ctx, c.info, sidNames{c.vfs, c.call, c.s.Session.Lookups})')]),
 ('a label dropped with a success', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('if c.named&unheldInformation != 0 {', 'if false {')]),
 ('an attribute and a scope dropped with a success', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('if c.named&unheldInformation != 0 {', 'if c.named&labelInformation != 0 {')]),
 ('a scope taken for no part', 'internal/adapter/smb/ops/queryinfo_security.go', './internal/adapter/smb/ops/', [('unheldInformation = labelInformation | attributeInformation | scopeInformation', 'unheldInformation = labelInformation | attributeInformation')]),
 ('a refused descriptor answered as a bad request', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('return descriptorError(err)', 'return err')]),
 ('a call for a set of nothing', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('if ch == (vfs.AttrChange{}) {', 'if false {')]),
 ('an owner and a group left out', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('Attrs: owned(vfs.Attrs{}, set), ', '')]),
 ('the lists left out', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [(', ACL: set.ACL}', '}')]),
 ('the owner left out', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('if set.Owner != nil {', 'if false {')]),
 ('the group left out', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('if set.Group != nil {', 'if false {')]),
 ('the owner and the lists in two calls', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('\treturn c.change(ctx, ch)\n}', '\tif err := c.change(ctx, vfs.AttrChange{Attrs: ch.Attrs}); err != nil {\n\t\treturn err\n\t}\n\treturn c.change(ctx, vfs.AttrChange{ACL: ch.ACL})\n}')]),
 ('the file read before the set', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('\tset, _, err := ', '\t_, _ = c.vfs.GetAttr(ctx, c.call, c.open.Ref.Handle)\n\tset, _, err := ')]),
 ('one right asked of every set', 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('setClass{run: setting.security}', 'setClass{right: 0x40000, run: setting.security}')]),
 ('a set of security not served', 'internal/adapter/smb/ops/setinfo.go', './internal/adapter/smb/ops/', [('\t\treturn securitySet, nil', '\t\trefusal = core.ErrNotSupported')]),
 ('the parts named lost', 'internal/adapter/smb/ops/setinfo.go', './internal/adapter/smb/ops/', [('named: a.AdditionalInformation, ', '')]),
 ('a change made without the open', 'internal/adapter/smb/ops/setinfo.go', './internal/adapter/smb/ops/', [('vfs.Target{H: c.open.Ref.Handle, Open: &c.open.Ref}, ch)', 'vfs.Target{H: c.open.Ref.Handle}, ch)')]),
 ('a failed change answered success', 'internal/adapter/smb/ops/setinfo.go', './internal/adapter/smb/ops/', [('ch)\n\treturn err\n}\n\n// keep', 'ch)\n\t_ = err\n\treturn nil\n}\n\n// keep')]),
 ("the owner's entries never folded", 'internal/adapter/translate/descriptoracl.go', './internal/adapter/smb/ops/', [('Parts: vfs.ACLListFlags | vfs.ACLFoldOwner}', 'Parts: vfs.ACLListFlags}')]),
 ("a list's flags not set", 'internal/adapter/translate/descriptoracl.go', './internal/adapter/smb/ops/', [('Parts: vfs.ACLListFlags | vfs.ACLFoldOwner}', 'Parts: vfs.ACLFoldOwner}')]),
 ("a set's lookups counted for no session", 'internal/adapter/smb/ops/setinfo_security.go', './internal/adapter/smb/ops/', [('sidNames{c.vfs, c.call, c.s.Session.Lookups}', 'sidNames{c.vfs, c.call, new(protocol.Lookups)}'), ('\t"github.com/cubbit/dittofs/internal/adapter/translate"', '\t"github.com/cubbit/dittofs/internal/adapter/smb/protocol"\n\t"github.com/cubbit/dittofs/internal/adapter/translate"')]),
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
