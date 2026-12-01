package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A field the generator cannot honour fails generation, naming the field,
// and nothing is written: a variable-length field with no maximum, a tag it
// does not know or that does not fit the field, a flag given a value, a type
// it cannot bound, and an attribute outside a well-formed bitmap struct or two
// on one bit (RFC 20 sections 5.1 and 5.2).
func TestGenerateRefuses(t *testing.T) {
	for _, c := range []struct{ src, want string }{
		{"type S struct { Name string }", "S.Name: a string with no maximum"},
		{"type S struct { B []byte }", "S.B: a variable-length opaque or array with no maximum"},
		{"type S struct { A []uint32 }", "S.A: a variable-length opaque or array with no maximum"},
		{"type S struct { A []string `xdr:\"max=2\"` }", "S.A: a variable-length array of a type other than an integer, a bool or a struct"},
		{"type S struct { A []struct{} `xdr:\"max=2\"` }", "S.A: a variable-length array of a type other than an integer, a bool or a struct"},
		{"type S struct { P *uint32 }", "S.P: optional data of a type other than a struct"},
		{"type S struct { P *int }", "S.P: optional data of a type other than a struct"},
		{"type S struct { P uint32 `xdr:\"arm\"` }", "S.P: arm on a type other than a pointer to a struct"},
		{"type S struct { A uint32 `xdr:\"min=1\"` }", `S.A: "min=1" is no xdr tag`},
		{"type S struct { A uint32 `xdr:\"since=0\"` }", `S.A: since="0" is not a count above zero`},
		{"type S struct { A uint32 `xdr:\"max=4\"` }", "S.A: max on a type of fixed length"},
		{"type S struct { N int }", "S.N: a type XDR's codec does not know: int"},
		{"type S struct { M map[string]uint32 }", "S.M: a type XDR's codec does not know: map[string]uint32"},
		{"type S struct { A [3]T }\ntype T struct{ X uint32 }", "S.A: a fixed-length array of a type other than an integer or a bool"},
		{"type S struct { A [3]int }", "S.A: a fixed-length array of a type other than an integer or a bool"},
		{"const n = 3\ntype S struct { A [n]uint32 }", "S.A: a fixed length that is not a literal count above zero"},
		{"type S struct { uint32 }", "S: an embedded field"},
		{"type S struct { _ struct{} }", "S._: a void arm is a blank field of type struct{}"},
		{"type S struct { A uint32 `xdr:\"case=1\"` }", "S.A: an arm outside a union"},
		{"type S struct { A uint32; D uint32 `xdr:\"union\"` }", "S.D: a union's discriminant is its struct's first field"},
		{"type U struct { D uint64 `xdr:\"union\"`; A uint32 `xdr:\"case=1\"` }", "U.D: a discriminant is a uint32"},
		{"type U struct { D uint32 `xdr:\"union,since=1\"`; A uint32 `xdr:\"case=1\"` }", "U.D: a discriminant is a uint32 on the wire in every version"},
		{"type U struct { D uint32 `xdr:\"union\"`; A uint32 }", "U.A: a union's field that is no arm"},
		{"type U struct { D uint32 `xdr:\"union\"`; A uint32 `xdr:\"case=x\"` }", `U.A: case="x" is not one uint32`},
		{"type U struct { D uint32 `xdr:\"union\"`; A, B uint32 `xdr:\"case=1\"` }", "U.B: a second arm for 1"},
		{"type U struct { D uint32 `xdr:\"union\"`; _ struct{} `xdr:\"default,since=1\"` }", "U._: a default arm takes no case and no since"},
		{"type U struct { D uint32 `xdr:\"union\"`; _ struct{} `xdr:\"default,case=2\"` }", "U._: a default arm takes no case and no since"},
		{"type U struct { D uint32 `xdr:\"union\"` }", "U: a union with no arm"},
		{"type S struct { L []T `xdr:\"list\"` }\ntype T struct{ X uint32 }", "S.L: a list with no maximum: tag it list,max=N"},
		{"type S struct { L []uint32 `xdr:\"list,max=2\"` }", "S.L: list on a type other than a slice of structs"},
		{"type S struct { L T `xdr:\"list,max=2\"` }\ntype T struct{ X uint32 }", "S.L: list on a type other than a slice of structs"},
		{"type S struct { L []T `xdr:\"list,max=2147483647\"` }\ntype T struct{ X uint32 }", "S.L: a largest encoding past 2147483647 bytes"},
		{"type L struct { Next *L }", "L.Next: a type that holds itself"},
		{"type A struct { B []B `xdr:\"max=2\"` }\ntype B struct { A *A }", "a type that holds itself"},
		{"type N uint32", "no struct types"},
		{"type S struct { B []byte `xdr:\"max=4294967296\"` }", `S.B: max="4294967296" is past an XDR length`},
		{"type S struct { B []byte `xdr:\"max=4294967295\"` }", "S.B: a largest encoding past 2147483647 bytes"},
		{"type S struct { A uint32 `xdr:\"since=4294967296\"` }", `S.A: since="4294967296" is past a minor version`},
		{"type S struct { A []T `xdr:\"max=65536\"` }\ntype T struct { B []byte `xdr:\"max=65536\"` }", "S.A: a largest encoding past 2147483647 bytes"},
		{"type U struct { D uint32 `xdr:\"union\"`; A []byte `xdr:\"case=1,max=2147483640\"` }", "U.A: a largest encoding past 2147483647 bytes"},
		{"type S struct { M [3]uint32 `xdr:\"bitmap\"` }", "S.M: a bitmap with no maximum"},
		{"type S struct { M []uint32 `xdr:\"bitmap,max=8\"` }", "S.M: bitmap on a type other than a fixed-length array of uint32"},
		{"type S struct { M [3]uint64 `xdr:\"bitmap,max=8\"` }", "S.M: bitmap on a type other than a fixed-length array of uint32"},
		{"type S struct { M [9]uint32 `xdr:\"bitmap,max=8\"` }", "S.M: a bitmap of 9 words, past its max of 8"},
		{"type S struct { M [3]uint32 `xdr:\"bitmap,max=8\"`; A [3]uint32 `xdr:\"attr=0,bitmap,max=8\"` }", "S.A: a bitmap attribute of 3 words, short of its max of 8"},
		{"type S struct { A uint32 `xdr:\"attr=x\"` }", `S.A: attr="x" is not an attribute number`},
		{"type S struct { A uint32 `xdr:\"attr=4294967296\"` }", `S.A: attr="4294967296" is not an attribute number`},
		{"type S struct { A uint32 `xdr:\"attr=1\"` }", "S.A: an attribute outside a bitmap struct"},
		{"type S struct { M [3]uint32 `xdr:\"bitmap,max=8,since=1\"`; A uint32 `xdr:\"attr=1\"` }", "S.A: an attribute outside a bitmap struct"},
		{"type U struct { D uint32 `xdr:\"union\"`; A uint32 `xdr:\"case=1,attr=1\"` }", "U.A: an attribute in a union"},
		{"type S struct { M [3]uint32 `xdr:\"bitmap,max=8\"`; A uint32 `xdr:\"attr=1\"`; B uint32 }", "S.B: a bitmap struct's field with no attr"},
		{"type S struct { M [1]uint32 `xdr:\"bitmap,max=8\"`; A uint32 `xdr:\"attr=32\"` }", "S.A: attribute 32 past the mask's 32 bits"},
		{"type S struct { M [3]uint32 `xdr:\"bitmap,max=8\"`; A uint32 `xdr:\"attr=1\"`; B uint64 `xdr:\"attr=1\"` }", "S.B: a second field for attribute 1"},
		{"type S struct { M [3]uint32 `xdr:\"bitmap,max=8\"`; A uint32 `xdr:\"attr=4\"`; B uint32 `xdr:\"attr=1\"` }", "S.B: attribute 1 after attribute 4"},
		{"type S struct { M [3]uint32 `xdr:\"bitmap,max=8\"`; P *T `xdr:\"attr=1\"` }\ntype T struct{ X uint32 }", "S.P: an attribute held by pointer"},
		{"type S struct { M [3]uint32 `xdr:\"bitmap,max=8\"`; A T `xdr:\"attr=1\"` }\ntype T struct { B *resources.Buf `xdr:\"max=8\"` }", "S.A: an attribute holding a lent segment"},
		{"type S struct { M [3]uint32 `xdr:\"bitmap,max=8\"`; A uint32 `xdr:\"attr=1\"` }", "S: a bitmap struct with no bool tagged unserved"},
		{"type S struct { A uint32; U uint32 `xdr:\"unserved\"` }", "S.U: unserved on a field other than a bool with no other tag"},
		{"type S struct { A uint32; U bool `xdr:\"unserved=false\"` }", `S.U: "unserved=false": unserved is a flag, which takes no value`},
		{"type S struct { A uint32; U bool `xdr:\"unserved\"` }", "S.U: unserved outside a bitmap struct"},
		{"type S struct { M [3]uint32 `xdr:\"bitmap,max=8\"`; A uint32 `xdr:\"attr=1\"`; U, V bool `xdr:\"unserved\"` }", "S.V: a second field tagged unserved"},
	} {
		t.Run(c.want, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "in.go"), []byte("package p\n\n"+c.src+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			src, err := generate(dir, []string{"in.go"})
			if err == nil {
				t.Fatalf("generated:\n%s", src)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("refused with %v, want %q", err, c.want)
			}
		})
	}
}

// The largest of each bound is taken: a since of 2^32-1, and the largest
// encoding 2^31-1 bytes allows, an opaque of 2147483640 bytes, 2147483644 with
// its count. A struct past it is refused once, at its innermost field, not
// again at each struct that holds it, through an array or not.
func TestTheLargestBound(t *testing.T) {
	gen := func(src string) error {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "in.go"), []byte("package p\n\n"+src+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := generate(dir, []string{"in.go"})
		return err
	}
	if err := gen("type S struct {\n\tA uint32 `xdr:\"since=4294967295\"`\n}"); err != nil {
		t.Errorf("a since of 4294967295 refused: %v", err)
	}
	if err := gen("type S struct {\n\tB []byte `xdr:\"max=2147483640\"`\n}"); err != nil {
		t.Errorf("an opaque of 2147483640 bytes refused: %v", err)
	}
	err := gen("type S struct {\n\tA []T `xdr:\"max=2\"`\n}\ntype T struct {\n\tB []byte `xdr:\"max=4294967295\"`\n}")
	if err == nil || strings.Count(err.Error(), "a largest encoding") != 1 || !strings.Contains(err.Error(), "T.B: ") {
		t.Errorf("refused with %v, want one refusal, at T.B", err)
	}
}

// A count is checked against the bytes left at its elements' least, never more
// than an element takes: a struct's fields on the wire in every version, a
// hyper, a fixed-length opaque or a fixed-length array at its size and any
// other at a word, a union's discriminant alone, since its arm may be void,
// and a bitmap struct's mask count and attrlist4 length, since it may hold no
// attribute.
func TestCountsBoundElementsAtTheirLeast(t *testing.T) {
	dir := t.TempDir()
	src := "package p\n\n" +
		"type S struct {\n\tA []E `xdr:\"max=2\"`\n\tB []U `xdr:\"max=2\"`\n\tC []F `xdr:\"max=2\"`\n}\n" +
		"type E struct {\n\tX uint32\n\tY uint64 `xdr:\"since=1\"`\n\tZ [8]byte\n}\n" +
		"type U struct {\n\tD uint32 `xdr:\"union\"`\n\tX uint64 `xdr:\"case=1\"`\n}\n" +
		"type F struct {\n\tH uint64\n\tI int64\n\tW [3]uint32\n}\n" +
		"type G struct {\n\tA []B `xdr:\"max=2\"`\n}\n" +
		"type B struct {\n\tM [3]uint32 `xdr:\"bitmap,max=8\"`\n\tX uint64 `xdr:\"attr=1\"`\n\tu bool `xdr:\"unserved\"`\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "in.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := generate(dir, []string{"in.go"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"d.Count(2, 12); n0 > 0 {\n\t\tx.A = make([]E, n0)",
		"d.Count(2, 4); n0 > 0 {\n\t\tx.B = make([]U, n0)",
		"d.Count(2, 28); n0 > 0 {\n\t\tx.C = make([]F, n0)",
		"d.Count(2, 8); n0 > 0 {\n\t\tx.A = make([]B, n0)",
	} {
		if !bytes.Contains(out, []byte(want)) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

// A list is RFC 4506 section 4.19's chain: its decode empties the slice, then
// for each TRUE flag checks the element against its maximum and the bytes
// left, at its least and the flag after it, before appending it; its encode
// refuses a slice past the maximum, writes TRUE before each element and FALSE
// after the last; and MaxWire counts a flag beside each element and the end.
func TestGenerateList(t *testing.T) {
	dir := t.TempDir()
	src := "package p\n\ntype S struct {\n\tL []E `xdr:\"list,max=5\"`\n}\n" +
		"type E struct {\n\tX uint64\n\tN string `xdr:\"max=8\"`\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "in.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := generate(dir, []string{"in.go"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"x.L = nil\n\tfor i0 := 0; d.Next(i0, 5, 16); i0++ {\n\t\tx.L = append(x.L, E{})\n\t\tx.L[i0].decodeXDR(d, v)\n\t}",
		"e.List(len(x.L), 5)\n\tfor i0 := range x.L {\n\t\te.Bool(true)\n\t\tx.L[i0].encodeXDR(e, out, v)\n\t}\n\te.Bool(false)",
		"n += 4 + 5*(4+(*E)(nil).MaxWire(v))",
		"return len(x.L) == 0",
	} {
		if !bytes.Contains(out, []byte(want)) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

// A bitmap struct is fattr4's codec (RFC 8881 section 3.3.7). Its decode
// zeroes the struct first; bounds attrlist4 by the most its attributes served
// at the version encode to; at a bit it does not serve, past the array too,
// sets unserved, clears the mask and ends with no error, reading no
// attribute; and reads each attribute under its bit's test, in bit order. The
// bits it serves grow with each since; its encode refuses a value with
// unserved set, and a bit it does not serve, naming it; and the file imports
// fmt for the errors that name what is wrong.
func TestGenerateBitmapStruct(t *testing.T) {
	dir := t.TempDir()
	src := "package p\n\ntype S struct {\n" +
		"\tMask [3]uint32 `xdr:\"bitmap,max=8\"`\n" +
		"\tType uint32 `xdr:\"attr=1\"`\n" +
		"\tSize uint64 `xdr:\"attr=4\"`\n" +
		"\tMode uint32 `xdr:\"attr=33\"`\n" +
		"\tCap uint32 `xdr:\"attr=76,since=1\"`\n" +
		"\tunserved bool `xdr:\"unserved\"`\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "in.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := generate(dir, []string{"in.go"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"import (\n\t\"fmt\"\n",
		"decodeXDR(d *wire.Decoder, v uint32) {\n\t*x = S{}\n",
		"if w := d.Uint32(); i < 3 {\n\t\t\tx.Mask[i] = w\n\t\t} else {\n\t\t\tpast |= w\n",
		"list := d.Opaque((*S)(nil).MaxWire(v) - 20)\n\tif d.Err != nil {\n\t\treturn\n\t}\n",
		"if m := x.servedXDR(v); past != 0 || x.Mask[0]&^m[0] != 0 ||",
		"x.Mask[2]&^m[2] != 0 {\n\t\tx.Mask = [3]uint32{}\n\t\tx.unserved = true\n\t\treturn\n\t}\n\tin := d\n",
		"encodeXDR(e *wire.Encoder, out *resources.Buf, v uint32) {\n\tif x.unserved {\n\t\tif e.Err == nil {",
		"m := [3]uint32{0x00000012, 0x00000002, 0x00000000}\n\tif v >= 1 {\n\t\tm[2] |= 0x00001000\n\t}",
		"e.Err = fmt.Errorf(\"nfs/wire: attribute %d has no field at minor version %d\", n, v)",
	} {
		if !bytes.Contains(out, []byte(want)) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	at := -1
	for _, read := range []string{
		"if x.Mask[0]&(1<<1) != 0 {\n\t\tx.Type = d.Uint32()",
		"if x.Mask[0]&(1<<4) != 0 {\n\t\tx.Size = d.Uint64()",
		"if x.Mask[1]&(1<<1) != 0 {\n\t\tx.Mode = d.Uint32()",
		"if x.Mask[2]&(1<<12) != 0 {\n\t\tx.Cap = d.Uint32()",
	} {
		i := bytes.Index(out, []byte(read))
		if i <= at {
			t.Fatalf("%q at %d, not after the attribute before it at %d, in:\n%s", read, i, at, out)
		}
		at = i
	}
}

// stale walks root for the files the generator wrote, known by their header,
// and returns how many it read and each that differs from a fresh run on the
// inputs its header names (RFC 20 section 5.1).
func stale(t *testing.T, root string) (checked int, differ []string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		first, _, _ := strings.Cut(string(b), "\n")
		run := generate
		inputs, ok := strings.CutPrefix(first, header)
		if !ok {
			if inputs, ok = strings.CutPrefix(first, typesHeader); !ok {
				return nil
			}
			run = generateTypes
		}
		inputs, _ = strings.CutSuffix(inputs, "; DO NOT EDIT.")
		checked++
		if fresh, err := run(filepath.Dir(path), strings.Fields(inputs)); err != nil || !bytes.Equal(fresh, b) {
			differ = append(differ, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return checked, differ
}

// Every generated file under the NFS adapter is what a fresh run of the
// generator writes, so a hand edit, or a change to the generator or to the
// structs not regenerated, fails here.
func TestGeneratedCodeIsFresh(t *testing.T) {
	checked, differ := stale(t, filepath.Join("..", ".."))
	if checked == 0 {
		t.Fatal("no generated file found: the walk matches nothing")
	}
	for _, path := range differ {
		t.Errorf("%s differs from a fresh run: run go generate in its directory", path)
	}
}

// Over its seed, a generated codec and a generated list of its structs, each
// edited by hand, the check reports both: a check that matched nothing, or
// compared nothing, would pass the tree too.
func TestFreshnessCheckFindsAHandEdit(t *testing.T) {
	checked, differ := stale(t, filepath.Join("testdata", "stale"))
	if checked != 2 || len(differ) != 2 {
		t.Errorf("read %d generated files and found %v differing, want the seed's two", checked, differ)
	}
}

// The list -types writes names every struct the codec is generated for, in
// the order they are declared, and nothing else.
func TestGenerateTypesListsEveryStruct(t *testing.T) {
	dir := t.TempDir()
	src := "package p\n\ntype N uint32\ntype B struct{ X N }\ntype A struct{ Y uint32 }\n"
	if err := os.WriteFile(filepath.Join(dir, "in.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := generateTypes(dir, []string{"in.go"})
	if err != nil {
		t.Fatal(err)
	}
	want := "return []any{\n\t\tnew(B),\n\t\tnew(A),\n\t}"
	if !bytes.Contains(out, []byte(want)) || bytes.Count(out, []byte("new(")) != 2 {
		t.Errorf("listed:\n%s\nwant B and A alone, in that order", out)
	}
}

// A codec written for package wire has no import of wire and no qualifier on
// its runtime, which is the package itself; for any other package both stay
// (RFC 20 section 5.1).
func TestGenerateInsideWire(t *testing.T) {
	for _, c := range []struct {
		pkg     string
		imports bool
	}{
		{"wire", false},
		{"wire_test", true},
		{"v4", true},
	} {
		t.Run(c.pkg, func(t *testing.T) {
			dir := t.TempDir()

			src := "package " + c.pkg + "\n\ntype S struct{ A uint32 }\n"
			if err := os.WriteFile(filepath.Join(dir, "in.go"), []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}

			out, err := generate(dir, []string{"in.go"})
			if err != nil {
				t.Fatal(err)
			}

			if got := bytes.Contains(out, []byte("nfs/wire\"")); got != c.imports {
				t.Errorf("import of wire is %v, want %v, in:\n%s", got, c.imports, out)
			}

			if !bytes.Contains(out, []byte("pkg/resources\"")) {
				t.Errorf("no import of pkg/resources in:\n%s", out)
			}

			q := ""
			if c.imports {
				q = "wire."
			}

			for _, want := range []string{
				":= " + q + "Decoder{B: b}",
				":= " + q + "Encoder{B: out.B}",
				"(d *" + q + "Decoder, v uint32)",
				"(e *" + q + "Encoder, out *resources.Buf, v uint32)",
			} {
				if !bytes.Contains(out, []byte(want)) {
					t.Errorf("no %q in:\n%s", want, out)
				}
			}
		})
	}
}
