package v4

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// codecNames are the methods the generator writes for a struct.
var codecNames = map[string]bool{
	"DecodeWire": true,
	"EncodeWire": true,
	"MaxWire":    true,
	"IsZero":     true,
	"decodeXDR":  true,
	"encodeXDR":  true,
	"servedXDR":  true,
}

// ownCodecs is each method of codecNames declared in a Go file of dir, its
// test files and the files the generator wrote aside, as its file, its line,
// its receiver's type and its name.
func ownCodecs(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no Go file in %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	var found []string
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if ast.IsGenerated(f) {
			continue
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || !codecNames[fn.Name.Name] {
				continue
			}
			recv := strings.TrimPrefix(types.ExprString(fn.Recv.List[0].Type), "*")
			found = append(found, fmt.Sprintf("%s:%d: %s.%s", filepath.Base(path), fset.Position(fn.Pos()).Line, recv, fn.Name.Name))
		}
	}
	return found
}

// No operation has a codec of its own: no file of the package but the one
// the generator wrote declares a method of the generated codec's names (RFC
// 21 section 11).
//
// decision: ILLEGAL's arguments decode themselves, taking every byte left in
// the COMPOUND, since an operation code no minor version defines has no
// layout for a tag to state. The exemption names that one type and method, so
// any other type that decodes itself fails here until it is named too.
func TestNoCodecOutsideTheGeneratedFile(t *testing.T) {
	for _, m := range ownCodecs(t, ".") {
		if strings.HasSuffix(m, " illegalArgs.DecodeWire") {
			continue
		}
		t.Errorf("%s: a codec method outside the generated file: tag the struct and run go generate", m)
	}
}

// The check finds the handler of its test data whose arguments decode
// themselves, and names its file, so the check above can fail.
func TestOwnCodecIsFound(t *testing.T) {
	got := ownCodecs(t, filepath.Join("testdata", "owncodec"))
	if len(got) != 1 || !strings.HasPrefix(got[0], "readdir.go:") || !strings.HasSuffix(got[0], " readdirArgs.DecodeWire") {
		t.Errorf("found %q, want readdir.go's readdirArgs.DecodeWire alone", got)
	}
}

// fattr reads the fattr4 knfsd wrote in its captured replies and SETATTR
// whole, each attribute by the number and type RFC 8881 gives it, and refuses
// with errAttrNotSupp the one that holds an attribute it does not serve,
// aclsupport (RFC 8881 sections 3.3.7, 5.6 and 5.7).
func TestFattrReadsCaptures(t *testing.T) {
	stamp := nfsTime{Seconds: 0x6b070103, NSeconds: 0x338570bd}
	for _, c := range []struct {
		name  string
		v     uint32
		at, n int // where the fattr4 starts, and its length
		want  fattr
	}{
		{"knfsd-nfs4-nfs40-putrootfh-getattr-reply", 0, 52, 16, fattr{Mask: [3]uint32{1 << 10}, LeaseTime: 90}},
		{"knfsd-nfs4-nfs41-putrootfh-getattr-reply", 1, 116, 48, fattr{
			Mask:   [3]uint32{1<<1 | 1<<3 | 1<<4 | 1<<8},
			Type:   2,
			Change: 0x6b0700f300000000,
			Size:   4096,
		}},
		// Both times set to the server's: settime4's default arm.
		{"knfsd-nfs4-nfs42-setattr-call", 2, 172, 24, fattr{Mask: [3]uint32{0, 1<<16 | 1<<22}}},
		{"knfsd-nfs4-nfs42-setattr-reply", 2, 116, 108, fattr{
			Mask:            [3]uint32{1<<1 | 1<<3 | 1<<8 | 1<<20, 1<<3 | 1<<13 | 1<<15 | 1<<20 | 1<<21 | 1<<23},
			Type:            1,
			Change:          0x6b070103338570bd,
			FSID:            fsid{Major: 0x1092},
			Fileid:          0x85,
			Numlinks:        1,
			TimeAccess:      stamp,
			TimeMetadata:    stamp,
			TimeModify:      stamp,
			MountedOnFileid: 0x85,
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got fattr
			n, err := got.DecodeWire(golden(t, c.name)[c.at:], c.v)
			if err != nil || n != c.n {
				t.Fatalf("at %d: read %d bytes of %d: %v", c.v, n, c.n, err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("at %d: read\n  %+v\nwant\n  %+v", c.v, got, c.want)
			}
		})
	}
	var a fattr
	if _, err := a.DecodeWire(golden(t, "knfsd-nfs4-nfs40-getattr-reply")[52:], 0); !errors.Is(err, errAttrNotSupp) {
		t.Errorf("a fattr4 holding aclsupport: %v, want errAttrNotSupp", err)
	}
}
