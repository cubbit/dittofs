package adaptertest

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/cubbit/dittofs/"

// outside is what an adapter may import from outside the module and the
// standard library, in any file. An entry is added by the change that needs
// it, with its reason.
var outside = []string{
	"go.opentelemetry.io/otel/trace",     // the tracing API Deps.Tracer names
	"go.opentelemetry.io/otel/attribute", // the tracing API's span attributes, which RFC 20 §10.2 lists
}

// outsideTests is what an adapter's test files may import besides.
var outsideTests = []string{
	"github.com/oiweiwei/go-msrpc/ndr",                  // the NDR decoder the RPC services' replies are checked with, no code of theirs
	"github.com/oiweiwei/go-msrpc/msrpc/dtyp",           // the types those messages share with other interfaces
	"github.com/oiweiwei/go-msrpc/msrpc/lsad/lsarpc/v0", // the local security authority's messages, its policy's
	"github.com/oiweiwei/go-msrpc/msrpc/lsat/lsarpc/v0", // and its lookups'
	"github.com/oiweiwei/go-msrpc/msrpc/srvs/srvsvc/v3", // the server service's messages, as that decoder reads them
	"github.com/oiweiwei/go-msrpc/msrpc/wkst/wkssvc/v1", // the workstation service's
	"github.com/pmezard/go-difflib/difflib",             // the frozen surface's test prints a diff against its golden files
	"go.opentelemetry.io/otel/sdk/trace",                // the tracing SDK, whose provider records the spans a test reads
	"go.opentelemetry.io/otel/sdk/trace/tracetest",      // the SDK's span recorder, the sink those spans end in
	"go.opentelemetry.io/otel/trace/noop",               // a tracer drawing no trace ID, as tracing off does
	"gopkg.in/yaml.v3",                                  // the NFS divergence list the wire scripts' tests read
}

// fileIO is the standard library a wire package may not import, each with the
// packages below it, but for net/netip, which is values only: a codec is a
// pure function of bytes.
var fileIO = []string{"os", "io/ioutil", "net", "syscall", "plugin"}

// retired is the paths the first adapters used and these do not: no package
// may exist at one, so nothing can import it either.
var retired = []string{
	"pkg/controlplane/runtime/adapters", // the runtime's adapter half
	"internal/adapter/common",           // shared helpers, now core's or a protocol's own
	"internal/adapter/pool",             // the buffer pool, now pkg/resources
	"internal/adapter/testruntime",      // the test runtime, now adaptertest
	"internal/adapter/auth",             // sign-in, now the service's
	"internal/adapter/nfs/rpc",          // the RPC layer, now the protocol's stages
	"internal/adapter/smb/session",      // sessions, now the protocol's own state
	"internal/adapter/smb/handlers",     // handlers, now rows of the protocol's tables
}

// entryMethods are the service's entry methods, by which a client reaches a
// share (RFC 20 §4.10).
var entryMethods = []string{"Root", "SecInfo", "ListShares"}

// entryFiles are the entry handlers' files, the only adapter files that may
// call an entry method (RFC 20 §4.10).
var entryFiles = []string{
	"internal/adapter/nfs/ops/mount/mnt.go",
	"internal/adapter/nfs/ops/mount/export.go",
	"internal/adapter/nfs/ops/v4/putrootfh.go",
	"internal/adapter/nfs/ops/v4/putpubfh.go",
	"internal/adapter/nfs/ops/v4/secinfo.go",
	"internal/adapter/smb/ops/tree_connect.go",
	"internal/adapter/smb/dcerpc/srvsvc/netshareenum.go",
	"internal/adapter/smb/dcerpc/srvsvc/netsharegetinfo.go",
}

// lockServiceDirs are the packages of the handlers a host's lock service
// reaches, NLM's and NSM's, whose calls the route states under NLMCaps,
// HostCall among them (RFC 17 section 3.0).
var lockServiceDirs = []string{
	"internal/adapter/nfs/ops/nlm",
	"internal/adapter/nfs/ops/nsm",
}

// maxLines is the most lines a hand-written adapter file has unless long
// lists it (RFC 20 §2.5).
const maxLines = 800

// long is the hand-written adapter files over maxLines. It only shrinks: a
// file brought under the limit, or gone, fails the test until its entry is
// dropped.
var long = []string{
	"internal/adapter/core/chain.go",
	"internal/adapter/core/hold.go",
	"internal/adapter/core/pipeline.go",
}

// under reports whether p is root or a package below it.
func under(p, root string) bool { return p == root || strings.HasPrefix(p, root+"/") }

// standard reports whether an import path is the standard library's: its
// first element has no dot.
func standard(imp string) bool {
	first, _, _ := strings.Cut(imp, "/")
	return !strings.Contains(first, ".")
}

// adapterOf names the adapter the package at dir belongs to: "core", "nfs",
// "smb", "adaptertest" or another directory of internal/adapter, or the
// protocol a constructor package builds; "" for a package that is no
// adapter's.
func adapterOf(dir string) string {
	if rest, ok := strings.CutPrefix(dir, "internal/adapter/"); ok {
		name, _, _ := strings.Cut(rest, "/")
		return name
	}
	if dir == "pkg/adapter/nfs" || dir == "pkg/adapter/smb" {
		return path.Base(dir)
	}

	return ""
}

// harnessOf names the protocol whose handler harness or scripted client the
// package at dir is, adaptertest/<protocol>harness or
// adaptertest/<protocol>client and the packages below it, and, in a test
// file, adaptertest/<protocol>wire, whose scripts start that protocol's
// server; "" for any other.
//
// decision: the wire suffix reaches the test files of a wire package only,
// since its production files hold no codec of that protocol while its tests
// start a real server of it, and the gss clause below passes test as false,
// so a wire test gains no gss. Withdraw it if a wire package's production
// file ever needs a protocol package.
func harnessOf(dir string, test bool) string {
	rest, ok := strings.CutPrefix(dir, "internal/adapter/adaptertest/")
	if !ok {
		return ""
	}
	suffixes := []string{"harness", "client"}
	if test {
		suffixes = append(suffixes, "wire")
	}
	name, _, _ := strings.Cut(rest, "/")
	for _, suffix := range suffixes {
		if proto, ok := strings.CutSuffix(name, suffix); ok && proto != "" {
			return proto
		}
	}
	return ""
}

// forbidden says why the file named file in dir may not import imp, or ""
// when it may.
func forbidden(dir, file, imp string) string {
	test := strings.HasSuffix(file, "_test.go")
	p, local := strings.CutPrefix(imp, module)
	if local && p == dir {
		return "" // a package's external tests import it
	}
	// decision: a benchmark program under bench/ may import adaptertest, for
	// the scripted clients that measure a server without a kernel client's
	// caches (RFC 20 §6.10): it ships in no binary and is held to the rules
	// below for anything else. Withdraw it if a bench program starts serving
	// requests.
	if local && !test && under(p, "internal/adapter/adaptertest") && !under(dir, "internal/adapter/adaptertest") {
		if under(dir, "bench") {
			return ""
		}
		return "adaptertest and its test protocol are imported by test files and benchmark programs only"
	}
	if name := adapterOf(dir); name != "" {
		if why := forbiddenToOps(dir, name, file, imp); why != "" {
			return why
		}
		return forbiddenToAnAdapter(dir, name, test, imp)
	}
	switch {
	case test:
		// A test file outside the adapters is held only to the pkg/ rule below.
		//
		// decision: it may import an implementation from outside pkg/, since
		// it never reaches a binary's build. Withdraw it if a package of test
		// helpers outside internal/adapter imports an implementation and
		// non-test code imports that package.
	case dir == "pkg/adapter/settings":
		if !standard(imp) {
			return "pkg/adapter/settings is a leaf: it imports the standard library only"
		}
	case dir == "pkg/adapter":
		ok := standard(imp) || slices.Contains(outside, imp) ||
			local && (p == "pkg/vfs" || p == "pkg/metrics" || p == "pkg/resources" || p == "pkg/adapter/settings")
		if !ok {
			return "pkg/adapter imports only the standard library, pkg/vfs, pkg/metrics, pkg/resources, pkg/adapter/settings and the tracing API"
		}
	}
	if local && under(dir, "pkg") && under(p, "internal/adapter") {
		return "no package under pkg/ but the two constructors imports an adapter's implementation"
	}
	// RFC 20 §2.5 and §3.5: outside pkg/ too, only the constructors import an
	// implementation, but for a sidecar that speaks a protocol's encoding,
	// which imports that protocol's wire package.
	sidecarWire := under(dir, "internal/sidecar") && path.Base(p) == "wire"
	if local && !test && under(p, "internal/adapter") && !sidecarWire {
		return "only the two constructors import an adapter's implementation; a sidecar may import a protocol's wire package"
	}

	return ""
}

// forbiddenToAnAdapter is forbidden for a package of the adapter name.
func forbiddenToAnAdapter(dir, name string, test bool, imp string) string {
	p, local := strings.CutPrefix(imp, module)
	wire := slices.Contains(strings.Split(dir, "/"), "wire")
	// decision: a protocol's generator, <protocol>/wire/gen, may import os:
	// RFC 20 §2.5 places it in wire/, and it reads and writes source files when
	// go generate runs it, never a peer's bytes; a main package, it is in no
	// adapter's build. It stays held to the standard library and to no network.
	// Withdraw it if wire/gen stops being a main package.
	generator := dir == "internal/adapter/"+name+"/wire/gen" && imp == "os"
	if why, ruled := forbiddenByGSS(dir, name, test, wire, imp); ruled {
		return why
	}
	// translate sits below the adapters with neutral types only, so every
	// adapter may import it and it imports none of them (RFC 20 sections 2.3
	// and 4.9).
	if name == "translate" {
		if standard(imp) || local && p == "pkg/vfs" {
			return ""
		}
		return "translate imports only the standard library and pkg/vfs"
	}
	// RPC over a pipe is kept apart from what carries the pipe's bytes, so it
	// could be served over another transport (RFC 20 section 3.1).
	if rpc := "internal/adapter/smb/dcerpc"; local && under(dir, rpc) && under(p, "internal/adapter/smb") && !under(p, rpc) {
		return "smb/dcerpc imports no SMB package"
	}
	switch {
	// decision: a wire package's test files may import fileIO, since a codec's
	// test reads its vectors from files and the rule keeps the codec pure, not
	// its test. Withdraw it if a wire test opens a connection.
	case wire && !test && !generator && imp != "net/netip" && slices.ContainsFunc(fileIO, func(r string) bool { return under(imp, r) }):
		return "a wire package does no file or network I/O"
	case standard(imp):
		return ""
	case wire && test && local && (under(p, "pkg/vfs/vfstest") || under(p, "internal/prof") || under(p, "internal/adapter/adaptertest")):
		return "" // what every adapter test may add; a wire test reads its vectors from files
	case wire && (!local || !under(p, "pkg/resources")):
		return "a wire package imports only the standard library and pkg/resources"
	case !local:
		if slices.Contains(outside, imp) || test && slices.Contains(outsideTests, imp) {
			return ""
		}
		return "an adapter imports, from outside the module, only what its list names"
	// decision: a wire package's test files may start the composed node,
	// nodetest, and write the records its run needs with the store's entity
	// types, since a wire script's DittoFS side runs against the node the
	// way its reference side runs against knfsd. It is test-only, and the
	// harnesses and scripted clients do not carry it. Withdraw it if nodetest
	// gains the setup a wire run needs, or a wire test reaches past the
	// records into the node.
	case test && local && strings.HasSuffix(path.Base(dir), "wire") && harnessOf(dir, test) != "" &&
		(p == "internal/node/nodetest" || p == "pkg/metadata/entity"):
		return ""
	case under(p, "pkg/vfs/vfstest"), under(p, "internal/prof"):
		if test || name == "adaptertest" {
			return ""
		}
		return "the service's test components and the profiler reach an adapter through its tests and adaptertest only"
	case under(p, "internal/adapter/adaptertest"):
		return "" // forbidden has refused it to a non-test file outside adaptertest
	case under(p, "internal/adapter/"+name), p == "internal/adapter/core" && !under(dir, "pkg"),
		p == "internal/adapter/translate" && !under(dir, "pkg"):
		return ""
	case under(p, "internal/adapter"):
		// decision: a protocol's harness or scripted client,
		// adaptertest/<protocol>harness or adaptertest/<protocol>client, may
		// import that protocol's packages and no other's, since it decodes
		// and lays out that protocol's messages for its tests. A wire
		// package's test files carry the same right, since they start a real
		// server of the protocol their scripts send to; its production files
		// do not carry one. It is test-only: the rule above already refuses
		// adaptertest to a non-test file outside it, so no serving package
		// reaches a protocol through it. Withdraw it if a serving package
		// ever imports one.
		if proto := harnessOf(dir, test); proto != "" {
			if under(p, "internal/adapter/"+proto) {
				return ""
			}
			return "a protocol's harness or scripted client imports only its own protocol's packages"
		}
		if name == "core" {
			return "core imports no protocol"
		}
		if under(dir, "pkg") {
			return "a constructor imports only its own protocol's implementation"
		}
		return "an adapter never imports another adapter"
	case p == "pkg/adapter/nfs", p == "pkg/adapter/smb":
		if under(dir, "pkg") {
			return "an adapter never imports another adapter"
		}
		return "an implementation package imports no constructor"
	case under(p, "pkg/vfs"), p == "pkg/adapter", p == "pkg/adapter/settings",
		under(p, "pkg/resources"), under(p, "pkg/metrics"), under(p, "internal/tlsconfig"):
		return ""
	}

	return "an adapter imports, of the module, only pkg/vfs, pkg/adapter, pkg/adapter/settings, pkg/resources, pkg/metrics, internal/tlsconfig, core and its own packages"
}

// forbiddenByGSS is gss's clause (RFC 20 §4.4, §2.3), and ruled is whether
// it decides imp: gss holds no secret, so it imports no identity component,
// and both protocols drive it, so it imports no protocol package while NFS,
// SMB and their harnesses and scripted clients import it. It alone decodes
// Kerberos messages, with gokrb5, and its tests mint tickets with
// identitytest.
func forbiddenByGSS(dir, name string, test, wire bool, imp string) (why string, ruled bool) {
	p, local := strings.CutPrefix(imp, module)
	if name != "gss" {
		// A wire package and serving code are left to the rules below: wire
		// imports no gss, and gsstest, test-only, reaches no serving file.
		// The harness lookup passes false, so a wire package's test files
		// gain no gss here: only the adapters' own branch hands them the
		// wire suffix, held to the protocol's own packages.
		if local && !wire && (test || !under(p, "internal/adapter/gss/gsstest")) &&
			under(p, "internal/adapter/gss") &&
			(name == "nfs" || name == "smb" || harnessOf(dir, false) != "") {
			return "", true
		}
		return "", false
	}
	switch {
	case under(imp, "github.com/jcmturner/gokrb5/v8"):
		return "", true
	case local && test && p == "pkg/identity/identitytest":
		return "", true
	case local && (under(p, "internal/identity") || under(p, "pkg/identity")):
		return "gss holds no secret: it imports no identity component", true
	case local && under(p, "internal/adapter") && !under(p, "internal/adapter/gss") && p != "internal/adapter/core" && !under(p, "internal/adapter/adaptertest"):
		return "gss imports no protocol package", true
	}
	return "", false
}

// ops reports whether the file named file in dir is an ops file RFC 20 §5.1
// and §7.1 hold: a command's codec_gen.go, or a file declaring its structs
// and handler.
//
// decision: an ops package's test files are not held: §2.5's ops file is
// <cmd>.go, and a handler test compares a reply's bytes (§7.2). Withdraw it
// if a test reads or writes a command's bytes in place of its codec.
func ops(dir, file string) bool {
	return adapterOf(dir) != "" && slices.Contains(strings.Split(dir, "/"), "ops") && !strings.HasSuffix(file, "_test.go")
}

// noBytes is why an ops file other than codec_gen.go may not read or write a
// byte (RFC 20 §5.1).
const noBytes = "an ops file reads and writes no bytes: its codec is generated"

// forbiddenToOps says why an ops file of the adapter name may not import imp,
// beside what an adapter may not: a generated codec_gen.go imports only what
// its protocol's wire may, and that wire, whose runtime it calls; any other
// imports no encoding/binary.
func forbiddenToOps(dir, name, file, imp string) string {
	if !ops(dir, file) {
		return ""
	}
	wire := "internal/adapter/" + name + "/wire"
	switch {
	case file != "codec_gen.go" && imp == "encoding/binary":
		return noBytes
	case file == "codec_gen.go" && imp != module+wire && forbiddenToAnAdapter(wire, name, false, imp) != "":
		return "a generated codec_gen.go imports only what a wire package may, and its protocol's wire"
	}

	return ""
}

// usesRuntime names each use in f, an ops file other than codec_gen.go, of
// what in its protocol's wire it may not name, under any name f imports wire
// as: the Decoder and Encoder the generated code alone calls, and any of
// funcs, the functions wire declares; and a dot import of wire, whose names
// the walk below cannot see. staticcheck's ST1001 flags a dot import too, but
// not one a nolint directive hides, and without RFC 20's reason. wire's other
// types, its constants and its variables it may name (RFC 20 §5.1, §7.1).
//
// ponytail: a call of a method of a wire type that reads or writes bytes,
// today nfs's Call and smb's Header, is not caught, as a syntactic walk
// cannot tell a value's type. Type-check the ops packages, in this test
// alone, once an ops package holds a value of one of those types.
func usesRuntime(rel, wire string, funcs map[string]bool, f *ast.File) []string {
	names := map[string]bool{}
	for _, spec := range f.Imports {
		if spec.Path.Value != strconv.Quote(module+wire) {
			continue
		}
		name := path.Base(wire)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name == "." {
			return []string{rel + ": imports " + module + wire + " with a dot: " + noBytes}
		}
		names[name] = true
	}
	if len(names) == 0 {
		return nil
	}
	var found []string
	ast.Inspect(f, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := s.X.(*ast.Ident); ok && names[x.Name] && (s.Sel.Name == "Decoder" || s.Sel.Name == "Encoder" || funcs[s.Sel.Name]) {
				found = append(found, rel+": uses "+x.Name+"."+s.Sel.Name+": "+noBytes)
			}
		}
		return true
	})

	return found
}

// entryCalls names each call of an entry method in f, the adapter file rel,
// unless rel is an entry handler's file.
//
// ponytail: the match is by method name, so a method of another type sharing
// one of those names is reported too, and a method value taken without a call
// is not. Type-check the adapter packages, in this test alone, if either is
// ever needed.
func entryCalls(rel string, f *ast.File) []string {
	if slices.Contains(entryFiles, rel) {
		return nil
	}
	var found []string
	ast.Inspect(f, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if s, ok := c.Fun.(*ast.SelectorExpr); ok && slices.Contains(entryMethods, s.Sel.Name) {
				found = append(found, rel+": calls "+types.ExprString(s)+", an entry method, outside the entry handlers' files")
			}
		}
		return true
	})

	return found
}

// lockLookups names each call of Lookup in f, the adapter file rel in dir,
// when dir is a lock service's package.
//
// decision: a lock service's handler calls no Lookup, since admission
// lowers no minimum for a HostCall Lookup, the walk below a share's root
// MNT makes, and NLMCaps states HostCall too: an NLM or NSM handler that
// looked a name up would inherit that exemption. Admission reads the
// capabilities and the method called, never the program (RFC 17 section
// 3.0), so this check, as the entry handlers' one for Root, SecInfo and
// ListShares, is what keeps the exemption MOUNT's. Withdraw it if a lock
// service must look a name up, and give that call a profile of its own.
func lockLookups(rel, dir string, f *ast.File) []string {
	if !slices.ContainsFunc(lockServiceDirs, func(d string) bool { return under(dir, d) }) {
		return nil
	}
	var found []string
	ast.Inspect(f, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Lookup" {
				found = append(found, rel+": calls "+types.ExprString(s)+", which a HostCall call makes past the share's minimums, from a lock service's handler")
			}
		}
		return true
	})

	return found
}

// declaredFuncs is the names of the functions, methods aside, that the
// package in dir declares in its files other than tests; none where dir
// holds no package.
func declaredFuncs(t *testing.T, dir string) map[string]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil {
				names[fn.Name.Name] = true
			}
		}
	}
	return names
}

// violations walks every Go file under root, test files and files behind a
// build tag included, and names each import the adapters' architecture
// forbids, each use of a wire runtime in an ops file, each package at a
// retired path, each call of an entry method outside the entry handlers'
// files, each hand-written adapter file over maxLines that long, the
// allowlist, does not hold, and each entry of long that is no such file. It leaves out what go builds no package of this module from:
// a directory below root named testdata or beginning with . or _, and another
// module, a directory holding a go.mod.
//
// ponytail: a package's path is read from its directory under root, so an
// import a replace directive or a vendored copy redirects would be missed.
// Load the packages, inside this test alone, if the module ever has either.
func violations(t *testing.T, root string, long []string) []string {
	t.Helper()
	var found []string
	over := map[string]bool{}             // the hand-written adapter files over maxLines
	funcs := map[string]map[string]bool{} // by wire package, its declared functions
	err := filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, file)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if file == root {
				return nil
			}
			if n := d.Name(); n == "testdata" || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(file, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") {
			return nil
		}
		dir := path.Dir(rel)
		for _, old := range retired {
			if under(dir, old) {
				found = append(found, rel+": a package at "+old+", a path the first adapters used")
			}
		}
		name := path.Base(rel)
		held := ops(dir, name) && name != "codec_gen.go"
		// decision: an adapter's test files are held to neither the entry
		// call sites nor the file size. A handler test reaches a share
		// through the service it sets up, which is no second path a client
		// can take, and a test's length is no handler's. Withdraw it if a
		// test helper in an adapter starts serving requests.
		adapterFile := adapterOf(dir) != "" && !strings.HasSuffix(name, "_test.go")
		mode := parser.ImportsOnly
		if adapterFile {
			mode = parser.SkipObjectResolution | parser.ParseComments
		}
		src, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, src, mode)
		if err != nil {
			found = append(found, rel+": its imports cannot be read: "+err.Error())
			return nil
		}
		for _, spec := range parsed.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			if why := forbidden(dir, name, imp); why != "" {
				found = append(found, rel+": imports "+imp+": "+why)
			}
		}
		if held {
			wire := "internal/adapter/" + adapterOf(dir) + "/wire"
			if _, ok := funcs[wire]; !ok {
				funcs[wire] = declaredFuncs(t, filepath.Join(root, wire))
			}
			found = append(found, usesRuntime(rel, wire, funcs[wire], parsed)...)
		}
		if adapterFile {
			found = append(found, entryCalls(rel, parsed)...)
			found = append(found, lockLookups(rel, dir, parsed)...)
			// decision: a generated file, recognised by Go's "// Code
			// generated ... DO NOT EDIT." header and not by its name, is not
			// counted: its generator's check holds it, failing a change whose
			// code differs from a fresh run, and an entry for it could never
			// be dropped. Withdraw it if a generated file is ever edited by
			// hand.
			if n := bytes.Count(src, []byte("\n")); n > maxLines && !ast.IsGenerated(parsed) {
				over[rel] = true
				if !slices.Contains(long, rel) {
					found = append(found, rel+": "+strconv.Itoa(n)+" lines, over "+strconv.Itoa(maxLines)+" and not on the allowlist")
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range long {
		if !over[f] {
			found = append(found, f+": on the allowlist, and no hand-written adapter file over "+strconv.Itoa(maxLines)+" lines: drop its entry")
		}
	}
	sort.Strings(found)

	return found
}

// No file of the repository imports what the adapters' architecture forbids
// (RFC 20 §2.3, §2.5, §7.1), and nothing is exempt.
func TestImports(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("the walk's root is not the module's: %v", err)
	}
	for _, v := range violations(t, root, long) {
		t.Error(v)
	}
}

// Over its seeds the check reports each violation once and no allowance: a
// rule that matches nothing, or one written so wide that it refuses an
// allowed import, fails here.
func TestImportCheckReportsEachSeededViolation(t *testing.T) {
	want := []string{
		"internal/adapter/auth/doc.go: a package at internal/adapter/auth, a path the first adapters used",
		"internal/adapter/adaptertest/nfswire/serve.go: imports github.com/cubbit/dittofs/internal/adapter/nfs: an adapter never imports another adapter",
		"internal/adapter/adaptertest/nfswire/serve.go: imports github.com/cubbit/dittofs/internal/adapter/nfs/wire: an adapter never imports another adapter",
		"internal/adapter/adaptertest/nfswire/gss_test.go: imports github.com/cubbit/dittofs/internal/adapter/gss: a protocol's harness or scripted client imports only its own protocol's packages",
		"internal/adapter/adaptertest/nfswire/node.go: imports github.com/cubbit/dittofs/internal/node/nodetest: an adapter imports, of the module, only pkg/vfs, pkg/adapter, pkg/adapter/settings, pkg/resources, pkg/metrics, internal/tlsconfig, core and its own packages",
		"internal/adapter/adaptertest/nfsharness/node_test.go: imports github.com/cubbit/dittofs/internal/node/nodetest: an adapter imports, of the module, only pkg/vfs, pkg/adapter, pkg/adapter/settings, pkg/resources, pkg/metrics, internal/tlsconfig, core and its own packages",
		"internal/adapter/common/doc.go: a package at internal/adapter/common, a path the first adapters used",
		"internal/adapter/adaptertest/nfsharness/smb.go: imports github.com/cubbit/dittofs/internal/adapter/smb/wire: a protocol's harness or scripted client imports only its own protocol's packages",
		"internal/adapter/core/metadata.go: imports github.com/cubbit/dittofs/pkg/metadata: an adapter imports, of the module, only pkg/vfs, pkg/adapter, pkg/adapter/settings, pkg/resources, pkg/metrics, internal/tlsconfig, core and its own packages",
		"internal/adapter/core/protocol.go: imports github.com/cubbit/dittofs/internal/adapter/nfs: core imports no protocol",
		"internal/adapter/core/protocol_test.go: imports github.com/cubbit/dittofs/internal/adapter/nfs: core imports no protocol",
		"internal/adapter/nfs/constructor.go: imports github.com/cubbit/dittofs/pkg/adapter/nfs: an implementation package imports no constructor",
		"internal/adapter/nfs/difflib.go: imports github.com/pmezard/go-difflib/difflib: an adapter imports, from outside the module, only what its list names",
		"internal/adapter/nfs/errgroup.go: imports golang.org/x/sync/errgroup: an adapter imports, from outside the module, only what its list names",
		"internal/adapter/gss/identity.go: imports github.com/cubbit/dittofs/internal/identity: gss holds no secret: it imports no identity component",
		"internal/adapter/gss/nfs.go: imports github.com/cubbit/dittofs/internal/adapter/nfs/wire: gss imports no protocol package",
		"internal/adapter/gss/gsstest/realm.go: imports github.com/cubbit/dittofs/pkg/identity/identitytest: gss holds no secret: it imports no identity component",
		"internal/adapter/nfs/krb5.go: imports github.com/jcmturner/gokrb5/v8/types: an adapter imports, from outside the module, only what its list names",
		"internal/adapter/nfs/gsstest.go: imports github.com/cubbit/dittofs/internal/adapter/gss/gsstest: an adapter never imports another adapter",
		"internal/adapter/nfs/wire/gss.go: imports github.com/cubbit/dittofs/internal/adapter/gss: a wire package imports only the standard library and pkg/resources",
		"internal/adapter/nfs/identity.go: imports github.com/cubbit/dittofs/pkg/identity: an adapter imports, of the module, only pkg/vfs, pkg/adapter, pkg/adapter/settings, pkg/resources, pkg/metrics, internal/tlsconfig, core and its own packages",
		"internal/adapter/nfs/mount/wire/gen/main.go: imports os: a wire package does no file or network I/O",
		"internal/adapter/nfs/ops/v3/binary.go: imports encoding/binary: an ops file reads and writes no bytes: its codec is generated",
		"internal/adapter/nfs/ops/v3/dot.go: imports github.com/cubbit/dittofs/internal/adapter/nfs/wire with a dot: an ops file reads and writes no bytes: its codec is generated",
		"internal/adapter/nfs/ops/v3/dottwice.go: imports github.com/cubbit/dittofs/internal/adapter/nfs/wire with a dot: an ops file reads and writes no bytes: its codec is generated",
		"internal/adapter/nfs/ops/v3/parse.go: uses wire.ParseCall: an ops file reads and writes no bytes: its codec is generated",
		"internal/adapter/nfs/ops/v3/twice.go: uses a.ParseCall: an ops file reads and writes no bytes: its codec is generated",
		"internal/adapter/nfs/ops/v4/codec_gen.go: imports os: a generated codec_gen.go imports only what a wire package may, and its protocol's wire",
		"internal/adapter/nfs/ops/v4/encoder.go: uses w.Encoder: an ops file reads and writes no bytes: its codec is generated",
		"internal/adapter/nfs/prof.go: imports github.com/cubbit/dittofs/internal/prof: the service's test components and the profiler reach an adapter through its tests and adaptertest only",
		"internal/adapter/nfs/rpc/doc.go: a package at internal/adapter/nfs/rpc, a path the first adapters used",
		"internal/adapter/nfs/service.go: imports github.com/cubbit/dittofs/pkg/vfs/vfstest: the service's test components and the profiler reach an adapter through its tests and adaptertest only",
		"internal/adapter/nfs/vfs_test.go: imports github.com/cubbit/dittofs/internal/vfs: an adapter imports, of the module, only pkg/vfs, pkg/adapter, pkg/adapter/settings, pkg/resources, pkg/metrics, internal/tlsconfig, core and its own packages",
		"internal/adapter/translate/core.go: imports github.com/cubbit/dittofs/internal/adapter/core: translate imports only the standard library and pkg/vfs",
		"internal/adapter/translate/core.go: imports github.com/cubbit/dittofs/pkg/resources: translate imports only the standard library and pkg/vfs",
		"internal/adapter/nfs/vfsx.go: imports github.com/cubbit/dittofs/pkg/vfsx: an adapter imports, of the module, only pkg/vfs, pkg/adapter, pkg/adapter/settings, pkg/resources, pkg/metrics, internal/tlsconfig, core and its own packages",
		"internal/adapter/nfs/wire/errgroup.go: imports golang.org/x/sync/errgroup: a wire package imports only the standard library and pkg/resources",
		"internal/adapter/nfs/wire/file.go: imports os: a wire package does no file or network I/O",
		"internal/adapter/nfs/wire/gen/net.go: imports net: a wire package does no file or network I/O",
		"internal/adapter/nfs/wire/gen/tools.go: imports golang.org/x/tools/go/packages: a wire package imports only the standard library and pkg/resources",
		"internal/adapter/nfs/wire/http.go: imports net/http: a wire package does no file or network I/O",
		"internal/adapter/nfs/wire/net.go: imports net: a wire package does no file or network I/O",
		"internal/adapter/nfs/wire/service.go: imports github.com/cubbit/dittofs/pkg/vfs: a wire package imports only the standard library and pkg/resources",
		"internal/adapter/nfs/wire/service_test.go: imports github.com/cubbit/dittofs/pkg/vfs: a wire package imports only the standard library and pkg/resources",
		"internal/adapter/pool/doc.go: a package at internal/adapter/pool, a path the first adapters used",
		"internal/adapter/smb/dcerpc/protocol.go: imports github.com/cubbit/dittofs/internal/adapter/smb/protocol: smb/dcerpc imports no SMB package",
		"internal/adapter/smb/dcerpc/srvsvc/wire_test.go: imports github.com/cubbit/dittofs/internal/adapter/smb/wire: smb/dcerpc imports no SMB package",
		"internal/adapter/smb/handlers/doc.go: a package at internal/adapter/smb/handlers, a path the first adapters used",
		"internal/adapter/smb/ops/binary.go: imports encoding/binary: an ops file reads and writes no bytes: its codec is generated",
		"internal/adapter/smb/ops/codec_gen.go: imports github.com/cubbit/dittofs/pkg/vfs: a generated codec_gen.go imports only what a wire package may, and its protocol's wire",
		"internal/adapter/smb/ops/decoder.go: uses wire.Decoder: an ops file reads and writes no bytes: its codec is generated",
		"internal/adapter/smb/other.go: imports github.com/cubbit/dittofs/internal/adapter/nfs: an adapter never imports another adapter",
		"internal/adapter/smb/session/sub/doc.go: a package at internal/adapter/smb/session, a path the first adapters used",
		"internal/adapter/testruntime/doc.go: a package at internal/adapter/testruntime, a path the first adapters used",
		"internal/node/impl.go: imports github.com/cubbit/dittofs/internal/adapter/nfs: only the two constructors import an adapter's implementation; a sidecar may import a protocol's wire package",
		"internal/node/proto.go: imports github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto: adaptertest and its test protocol are imported by test files and benchmark programs only",
		"bench/nfsops/impl.go: imports github.com/cubbit/dittofs/internal/adapter/nfs: only the two constructors import an adapter's implementation; a sidecar may import a protocol's wire package",
		"internal/sidecar/portmap/impl.go: imports github.com/cubbit/dittofs/internal/adapter/nfs: only the two constructors import an adapter's implementation; a sidecar may import a protocol's wire package",
		"pkg/adapter/core.go: imports github.com/cubbit/dittofs/internal/adapter/core: pkg/adapter imports only the standard library, pkg/vfs, pkg/metrics, pkg/resources, pkg/adapter/settings and the tracing API",
		"pkg/adapter/errgroup.go: imports golang.org/x/sync/errgroup: pkg/adapter imports only the standard library, pkg/vfs, pkg/metrics, pkg/resources, pkg/adapter/settings and the tracing API",
		"pkg/adapter/nfs/core.go: imports github.com/cubbit/dittofs/internal/adapter/core: a constructor imports only its own protocol's implementation",
		"pkg/adapter/nfs/other.go: imports github.com/cubbit/dittofs/internal/adapter/smb: a constructor imports only its own protocol's implementation",
		"pkg/adapter/nfs/smb.go: imports github.com/cubbit/dittofs/pkg/adapter/smb: an adapter never imports another adapter",
		"pkg/adapter/settings/service.go: imports github.com/cubbit/dittofs/pkg/vfs: pkg/adapter/settings is a leaf: it imports the standard library only",
		"pkg/adapter/vfstest.go: imports github.com/cubbit/dittofs/pkg/vfs/vfstest: pkg/adapter imports only the standard library, pkg/vfs, pkg/metrics, pkg/resources, pkg/adapter/settings and the tracing API",
		"pkg/controlplane/runtime/adapters/doc.go: a package at pkg/controlplane/runtime/adapters, a path the first adapters used",
		"pkg/other/core.go: imports github.com/cubbit/dittofs/internal/adapter/core: no package under pkg/ but the two constructors imports an adapter's implementation",
		"pkg/other/core_test.go: imports github.com/cubbit/dittofs/internal/adapter/core: no package under pkg/ but the two constructors imports an adapter's implementation",
		"internal/adapter/nfs/ops/v4/lookup.go: calls svc.Root, an entry method, outside the entry handlers' files",
		"internal/adapter/nfs/ops/v4/lookup.go: calls svc.SecInfo, an entry method, outside the entry handlers' files",
		"internal/adapter/nfs/ops/v4/lookup.go: calls svc.ListShares, an entry method, outside the entry handlers' files",
		"internal/adapter/nfs/ops/nlm/lookup.go: calls svc.Lookup, which a HostCall call makes past the share's minimums, from a lock service's handler",
		"internal/adapter/nfs/ops/nsm/lookup.go: calls svc.Lookup, which a HostCall call makes past the share's minimums, from a lock service's handler",
		"internal/adapter/core/server.go: 801 lines, over 800 and not on the allowlist",
		"internal/adapter/core/hold.go: on the allowlist, and no hand-written adapter file over 800 lines: drop its entry",
		"internal/adapter/core/gone.go: on the allowlist, and no hand-written adapter file over 800 lines: drop its entry",
	}
	// The seeds' own allowlist: pipeline.go is over the limit, hold.go is at
	// it and gone.go is no file.
	long := []string{"internal/adapter/core/pipeline.go", "internal/adapter/core/hold.go", "internal/adapter/core/gone.go"}
	got := violations(t, filepath.Join("testdata", "imports"), long)
	for _, g := range got {
		if !slices.Contains(want, g) {
			t.Errorf("reported, and not a seeded violation:\n  %s", g)
		}
	}
	for _, w := range want {
		if n := len(slices.DeleteFunc(slices.Clone(got), func(g string) bool { return g != w })); n != 1 {
			t.Errorf("reported %d times, want once:\n  %s", n, w)
		}
	}
}
