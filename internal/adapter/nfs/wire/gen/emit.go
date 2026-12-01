package main

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

func pad4(n int) int { return n + (4-n%4)%4 }

// least is a lower bound on the bytes an array's element of t encodes to,
// which bounds a claimed count by the bytes left before the array is made: its
// size for a hyper, a fixed-length opaque or a fixed-length array; a word for
// any other kind but a struct, every XDR item taking at least one (RFC 4506
// section 3); a union's discriminant for a union, whose arm may be void; the
// mask's count and attrlist4's length for a bitmap struct, whose attributes
// may be none; and for any other struct, its fields' on the wire in every
// version.
func (g *gen) least(t *xtype) int {
	switch t.kind {
	case kUint64, kInt64, kFixed, kVector:
		n, _ := g.size(t)
		return n
	case kStruct:
		s := g.byName[t.name]
		if s.union {
			return 4
		}
		if s.bitmap {
			return 8
		}
		n := 0
		for _, f := range s.fields {
			if f.since == 0 {
				n += g.least(f.t)
			}
		}
		return n
	}
	return 4
}

// size is the most bytes t encodes to: a count, or, where a struct's MaxWire
// takes part, an expression.
func (g *gen) size(t *xtype) (int, string) {
	switch t.kind {
	case kUint64, kInt64:
		return 8, ""
	case kFixed:
		return pad4(t.n), ""
	case kVector:
		n, _ := g.size(t.elem)
		return t.n * n, ""
	case kOpaque, kString:
		return 4 + pad4(t.n), ""
	case kSegment:
		return 4 + pad4(t.n), ""
	case kArray:
		n, expr := g.size(t.elem)
		if expr == "" {
			return 4 + t.n*n, ""
		}
		return 0, fmt.Sprintf("4 + %d*%s", t.n, expr)
	case kList:
		// A flag before each element and the end's after the last.
		_, expr := g.size(t.elem)
		return 0, fmt.Sprintf("4 + %d*(4+%s)", t.n, expr)
	case kOptional:
		_, expr := g.size(t.elem)
		return 0, "4 + " + expr
	case kArm:
		return g.size(t.elem)
	case kStruct:
		return 0, fmt.Sprintf("(*%s)(nil).MaxWire(v)", t.name)
	case kBitmap:
		return 4 + 4*t.n, "" // the encoder writes no more words than the array holds
	}
	return 4, ""
}

func (g *gen) sizeExpr(t *xtype) string {
	n, expr := g.size(t)
	if expr == "" {
		return strconv.Itoa(n)
	}
	return expr
}

func goType(t *xtype) string {
	switch {
	case t.name != "":
		return t.name
	case t.kind == kSegment:
		return "*resources.Buf"
	case t.kind == kFixed:
		return fmt.Sprintf("[%d]byte", t.n)
	case t.kind == kVector || t.kind == kBitmap:
		return fmt.Sprintf("[%d]%s", t.n, goType(t.elem))
	case t.kind == kArray || t.kind == kList:
		return "[]" + goType(t.elem)
	}
	return [...]string{kUint32: "uint32", kUint64: "uint64", kInt64: "int64", kBool: "bool"}[t.kind]
}

// prims is how the runtime reads and writes each basic kind, and the Go type
// it reads and writes, which a field of another type converts to and from.
var prims = map[kind]struct{ read, write, typ string }{
	kUint32: {"d.Uint32()", "e.Uint32", "uint32"},
	kUint64: {"d.Uint64()", "e.Uint64", "uint64"},
	kInt64:  {"d.Uint64()", "e.Uint64", "uint64"},
	kBool:   {"d.Bool()", "e.Bool", "bool"},
}

func (g *gen) decode(b *bytes.Buffer, lv string, t *xtype, depth int) {
	switch t.kind {
	case kUint32, kUint64, kInt64, kBool:
		p, val := prims[t.kind], prims[t.kind].read
		if goType(t) != p.typ {
			val = goType(t) + "(" + val + ")"
		}
		fmt.Fprintf(b, "%s = %s\n", lv, val)
	case kFixed:
		fmt.Fprintf(b, "d.Fixed(%s[:])\n", lv)
	case kOpaque:
		fmt.Fprintf(b, "%s = d.Opaque(%d)\n", lv, t.n)
	case kSegment:
		fmt.Fprintf(b, "%s = &resources.Buf{B: d.Opaque(%d)}\n", lv, t.n)
	case kString:
		fmt.Fprintf(b, "%s = d.String(%d)\n", lv, t.n)
	case kVector:
		fmt.Fprintf(b, "for i%d := range %s {\n", depth, lv)
		g.decode(b, fmt.Sprintf("%s[i%d]", lv, depth), t.elem, depth+1)
		b.WriteString("}\n")
	case kArray:
		fmt.Fprintf(b, "if n%[1]d := d.Count(%[2]d, %[3]d); n%[1]d > 0 {\n%[4]s = make(%[5]s, n%[1]d)\nfor i%[1]d := range %[4]s {\n",
			depth, t.n, g.least(t.elem), lv, goType(t))
		g.decode(b, fmt.Sprintf("%s[i%d]", lv, depth), t.elem, depth+1)
		b.WriteString("}\n}\n")
	case kList:
		// Each element is checked against the bytes left, at its least and
		// the flag after it, before it is appended.
		fmt.Fprintf(b, "%[2]s = nil\nfor i%[1]d := 0; d.Next(i%[1]d, %[3]d, %[4]d); i%[1]d++ {\n%[2]s = append(%[2]s, %[5]s{})\n",
			depth, lv, t.n, g.least(t.elem)+4, goType(t.elem))
		g.decode(b, fmt.Sprintf("%s[i%d]", lv, depth), t.elem, depth+1)
		b.WriteString("}\n")
	case kOptional:
		fmt.Fprintf(b, "if d.Bool() {\n%[1]s = new(%[2]s)\n%[1]s.decodeXDR(d, v)\n}\n", lv, t.elem.name)
	case kArm:
		b.WriteString("d.StatusArm()\n")
	case kStruct:
		fmt.Fprintf(b, "%s.decodeXDR(d, v)\n", lv)
	case kBitmap:
		// The array is zeroed first, so a reused value keeps no word past
		// those sent. The count is checked against the bytes left before a
		// word is read. An array of the max holds every word; a narrower one,
		// an attribute request's, drops those past it.
		fmt.Fprintf(b, "%s = %s{}\n", lv, goType(t))
		if t.n == t.max {
			fmt.Fprintf(b, "for i%[1]d, n%[1]d := 0, d.Count(%[2]d, 4); i%[1]d < n%[1]d; i%[1]d++ {\n%[3]s[i%[1]d] = d.Uint32()\n}\n",
				depth, t.max, lv)
			break
		}
		fmt.Fprintf(b, "for i%[1]d, n%[1]d := 0, d.Count(%[2]d, 4); i%[1]d < n%[1]d; i%[1]d++ {\nif w := d.Uint32(); i%[1]d < %[3]d {\n%[4]s[i%[1]d] = w\n}\n}\n",
			depth, t.max, t.n, lv)
	}
}

func (g *gen) encode(b *bytes.Buffer, lv string, t *xtype, depth int) {
	switch t.kind {
	case kUint32, kUint64, kInt64, kBool:
		p, val := prims[t.kind], lv
		if goType(t) != p.typ {
			val = p.typ + "(" + lv + ")"
		}
		fmt.Fprintf(b, "%s(%s)\n", p.write, val)
	case kFixed:
		fmt.Fprintf(b, "e.Fixed(%s[:])\n", lv)
	case kOpaque:
		fmt.Fprintf(b, "e.Opaque(%s, %d)\n", lv, t.n)
	case kSegment:
		// A nil segment is the field's zero: an empty opaque, decoder-symmetric
		// where a zero count decodes to a non-nil empty buffer.
		fmt.Fprintf(b, "if %s != nil {\ne.Count(len(%s.B), %d)\nout.B = e.B\nout.Attach(%s)\ne.B = out.B\nfor i := (4 - len(%s.B) %% 4) %% 4; i > 0; i-- {\n e.B = append(e.B, 0)\n}\n} else {\ne.Count(0, %d)\n}\n", lv, lv, t.n, lv, lv, t.n)
	case kString:
		fmt.Fprintf(b, "e.String(%s, %d)\n", lv, t.n)
	case kVector:
		fmt.Fprintf(b, "for i%d := range %s {\n", depth, lv)
		g.encode(b, fmt.Sprintf("%s[i%d]", lv, depth), t.elem, depth+1)
		b.WriteString("}\n")
	case kArray:
		fmt.Fprintf(b, "e.Count(len(%[2]s), %[3]d)\nfor i%[1]d := range %[2]s {\n", depth, lv, t.n)
		g.encode(b, fmt.Sprintf("%s[i%d]", lv, depth), t.elem, depth+1)
		b.WriteString("}\n")
	case kList:
		fmt.Fprintf(b, "e.List(len(%[2]s), %[3]d)\nfor i%[1]d := range %[2]s {\ne.Bool(true)\n", depth, lv, t.n)
		g.encode(b, fmt.Sprintf("%s[i%d]", lv, depth), t.elem, depth+1)
		b.WriteString("}\ne.Bool(false)\n")
	case kOptional:
		fmt.Fprintf(b, "e.Bool(%[1]s != nil)\nif %[1]s != nil {\n%[1]s.encodeXDR(e, out, v)\n}\n", lv)
	case kArm:
		// No discriminant: the status before the reply selects the arm.
		fmt.Fprintf(b, "if %[1]s != nil {\n%[1]s.encodeXDR(e, out, v)\n}\n", lv)
	case kStruct:
		fmt.Fprintf(b, "%s.encodeXDR(e, out, v)\n", lv)
	case kBitmap:
		// As many words as the highest one set, none when none is.
		fmt.Fprintf(b, "{\nn := %[1]d\nfor n > 0 && %[2]s[n-1] == 0 {\nn--\n}\ne.Count(n, %[3]d)\nfor _, w := range %[2]s[:n] {\ne.Uint32(w)\n}\n}\n",
			t.n, lv, t.max)
	}
}

func zero(lv string, t *xtype) string {
	switch t.kind {
	case kBool:
		return "!" + lv
	case kString:
		return lv + ` == ""`
	case kOpaque, kArray, kList:
		return "len(" + lv + ") == 0"
	case kFixed, kVector, kBitmap:
		return lv + " == " + goType(t) + "{}"
	case kOptional, kArm, kSegment:
		return lv + " == nil"
	case kStruct:
		return lv + ".IsZero()"
	}
	return lv + " == 0"
}

// since writes body, under a check of the version where the field is not on
// the wire in every one.
func since(b *bytes.Buffer, n int, body func()) {
	if n == 0 {
		body()
		return
	}
	fmt.Fprintf(b, "if v >= %d {\n", n)
	body()
	b.WriteString("}\n")
}

// methods writes s's four methods, and the two its decoder and encoder nest
// through. The version is a uint32, which RFC 20 section 4.7's core.Version
// aliases, as section 7.1 keeps core out of a codec_gen.go's imports. A nil
// receiver encodes as the empty struct: section 4.7's encoder accepts a nil
// reply, writing its fail arm whole from an empty one, since a reply's zero
// value is its fail arm, each arm its status selects an arm field left nil.
// A handler sets exactly the arm its status selects, at most one; MaxWire
// counts every arm, a bound over the one written.
//
// decision: a struct with an arm field refuses its decode at the arm, since
// the status that selects the arm is the header's and core decodes no reply;
// skipped, the arm's bytes would be read as the fields after it. Overturned
// when something decodes a reply beside its status.
func (g *gen) methods(b *bytes.Buffer, s *strct) {
	fmt.Fprintf(b, `
func (x *%[1]s) DecodeWire(b []byte, v uint32) (int, error) {
	d := %[2]sDecoder{B: b}
	x.decodeXDR(&d, v)
	return d.N, d.Err
}

func (x *%[1]s) EncodeWire(v uint32, out *resources.Buf) error {
	if x == nil {
		x = new(%[1]s)
	}
	e := %[2]sEncoder{B: out.B}
	x.encodeXDR(&e, out, v)
	if e.Err != nil {
		return e.Err
	}
	out.B = e.B
	return nil
}
`, s.name, g.q)

	fields := s.fields
	if s.union {
		fields = s.fields[:1]
	}

	fmt.Fprintf(b, "\nfunc (x *%s) decodeXDR(d *%sDecoder, v uint32) {\n", s.name, g.q)
	if s.bitmap {
		g.decodeAttrs(b, s)
	} else {
		for _, f := range fields {
			since(b, f.since, func() { g.decode(b, "x."+f.name, f.t, 0) })
		}
	}
	if s.union {
		g.arms(b, s, "d", func(f field) { g.decode(b, "x."+f.name, f.t, 0) })
	}
	b.WriteString("}\n")

	fmt.Fprintf(b, "\nfunc (x *%s) encodeXDR(e *%sEncoder, out *resources.Buf, v uint32) {\n", s.name, g.q)
	if s.bitmap {
		g.encodeAttrs(b, s)
	} else {
		for _, f := range fields {
			since(b, f.since, func() { g.encode(b, "x."+f.name, f.t, 0) })
		}
	}
	if s.union {
		g.arms(b, s, "e", func(f field) { g.encode(b, "x."+f.name, f.t, 0) })
	}
	b.WriteString("}\n")

	if s.bitmap {
		g.served(b, s)
	}

	fmt.Fprintf(b, "\nfunc (*%s) MaxWire(v uint32) int {\n", s.name)
	g.maxWire(b, s)
	b.WriteString("}\n")

	var terms []string
	for _, f := range s.fields {
		if f.name != "_" {
			terms = append(terms, zero("x."+f.name, f.t))
		}
	}
	if s.unserved != nil {
		terms = append(terms, zero("x."+s.unserved.name, s.unserved.t))
	}
	if len(terms) == 0 {
		terms = []string{"true"} // a void struct, always its zero
	}
	fmt.Fprintf(b, "\nfunc (x *%s) IsZero() bool {\nreturn %s\n}\n", s.name, strings.Join(terms, " &&\n"))
}

// bit is the test of attribute f's bit in mask: bit f.attr%32 of word
// f.attr/32 (RFC 8881 section 3.3.7).
func bit(mask string, f field) string {
	return fmt.Sprintf("%s[%d]&(1<<%d) != 0", mask, f.attr/32, f.attr%32)
}

// unserved is the test that mask holds a bit outside m, servedXDR's answer.
func unserved(mask string, words int) string {
	terms := make([]string, words)
	for i := range terms {
		terms[i] = fmt.Sprintf("%s[%d]&^m[%d] != 0", mask, i, i)
	}
	return strings.Join(terms, " || ")
}

// decodeAttrs writes a bitmap struct's decode, fattr4's (RFC 8881 section
// 3.3.7): the struct zeroed, so a reused value holds nothing the client did
// not send; the mask; attrlist4, whole, as an opaque bounded by the most the
// attributes served at the version encode to; then, from attrlist4 alone,
// each attribute whose bit is set, in bit order, refusing bytes left after
// the last.
//
// decision: a bit with no field, one whose field is not on the wire at the
// version, or any bit past the mask's array, a newer client's attribute,
// sets the struct's field tagged unserved and clears the mask, so no
// attribute reads as present, and no attribute is read, the decode ending
// past attrlist4 with no error: attrlist4 holds no attribute's length, so the
// decode cannot skip one and read the next, and the caller answers such a
// value as naming an attribute it does not serve, which a decode error cannot
// carry, since the caller wraps every member's decode error as one.
// Overturned if that wrapping carries the decode's own cause: the decode
// could then refuse such a value itself.
func (g *gen) decodeAttrs(b *bytes.Buffer, s *strct) {
	mask := s.fields[0]
	lv := "x." + mask.name
	fmt.Fprintf(b, "*x = %s{}\nvar past uint32\n", s.name)
	fmt.Fprintf(b, "for i, n := 0, d.Count(%[1]d, 4); i < n; i++ {\nif w := d.Uint32(); i < %[2]d {\n%[3]s[i] = w\n} else {\npast |= w\n}\n}\n",
		mask.t.max, mask.t.n, lv)
	// MaxWire less the mask's count and words and attrlist4's length.
	fmt.Fprintf(b, "list := d.Opaque((*%s)(nil).MaxWire(v) - %d)\nif d.Err != nil {\nreturn\n}\n", s.name, 4+4*mask.t.n+4)
	fmt.Fprintf(b, "if m := x.servedXDR(v); past != 0 || %s {\n%s = %s{}\nx.%s = true\nreturn\n}\n",
		unserved(lv, mask.t.n), lv, goType(mask.t), s.unserved.name)
	fmt.Fprintf(b, "in := d\nd = &%sDecoder{B: list}\n", g.q)
	for _, f := range s.fields[1:] {
		fmt.Fprintf(b, "if %s {\n", bit(lv, f))
		g.decode(b, "x."+f.name, f.t, 0)
		b.WriteString("}\n")
	}
	b.WriteString("if d.Err == nil && d.N != len(d.B) {\nd.Err = fmt.Errorf(\"nfs/wire: %d bytes of attrlist4 past its last attribute\", len(d.B)-d.N)\n}\nin.Err = d.Err\n")
}

// encodeAttrs writes a bitmap struct's encode: the mask, then attrlist4 of
// each attribute whose bit is set, in bit order, its length written last,
// into the word before them. A value whose field tagged unserved is set, and
// a bit with no field or one whose field is not on the wire at the version,
// are refused, the bit named, with an error of the encoder's own, never the
// one a caller answers a client's such bit with: the server filled the value,
// and MaxWire does not count such a bit.
func (g *gen) encodeAttrs(b *bytes.Buffer, s *strct) {
	mask := s.fields[0]
	lv := "x." + mask.name
	fmt.Fprintf(b, "if x.%s {\nif e.Err == nil {\ne.Err = fmt.Errorf(\"nfs/wire: a %s naming an attribute it has no field for\")\n}\nreturn\n}\n",
		s.unserved.name, s.name)
	fmt.Fprintf(b, "if m := x.servedXDR(v); %[1]s {\nfor n := range %[2]d {\nif e.Err == nil && %[3]s[n/32]&^m[n/32]&(1<<(n%%32)) != 0 {\ne.Err = fmt.Errorf(\"nfs/wire: attribute %%d has no field at minor version %%d\", n, v)\n}\n}\nreturn\n}\n",
		unserved(lv, mask.t.n), 32*mask.t.n, lv)
	g.encode(b, lv, mask.t, 0)
	b.WriteString("at := len(e.B)\ne.Uint32(0)\n")
	for _, f := range s.fields[1:] {
		fmt.Fprintf(b, "if %s {\n", bit(lv, f))
		g.encode(b, "x."+f.name, f.t, 0)
		b.WriteString("}\n")
	}
	b.WriteString("n := uint32(len(e.B) - at - 4)\ne.B[at], e.B[at+1], e.B[at+2], e.B[at+3] = byte(n>>24), byte(n>>16), byte(n>>8), byte(n)\n")
}

// served writes a bitmap struct's servedXDR: the bits of its mask a field
// stands for at a version, each from the version its since names.
func (g *gen) served(b *bytes.Buffer, s *strct) {
	words := s.fields[0].t.n
	from := map[int][]uint32{} // the bits each since adds
	var sinces []int
	for _, f := range s.fields[1:] {
		if from[f.since] == nil {
			from[f.since] = make([]uint32, words)
			sinces = append(sinces, f.since)
		}
		from[f.since][f.attr/32] |= 1 << (f.attr % 32)
	}
	slices.Sort(sinces)
	base := from[0]
	if base == nil {
		base = make([]uint32, words)
	}
	lits := make([]string, words)
	for i, w := range base {
		lits[i] = fmt.Sprintf("0x%08x", w)
	}
	fmt.Fprintf(b, "\nfunc (*%s) servedXDR(v uint32) [%d]uint32 {\nm := [%d]uint32{%s}\n", s.name, words, words, strings.Join(lits, ", "))
	for _, n := range sinces {
		if n == 0 {
			continue
		}
		fmt.Fprintf(b, "if v >= %d {\n", n)
		for i, w := range from[n] {
			if w != 0 {
				fmt.Fprintf(b, "m[%d] |= 0x%08x\n", i, w)
			}
		}
		b.WriteString("}\n")
	}
	b.WriteString("return m\n}\n")
}

// arms writes a union's switch on its discriminant: an arm is chosen only in
// the versions it is on the wire in, and a value that chooses none takes the
// default arm, or is refused (RFC 4506 section 4.15).
func (g *gen) arms(b *bytes.Buffer, s *strct, coder string, body func(field)) {
	disc := s.fields[0]
	b.WriteString("switch {\n")
	var def *field
	for _, f := range s.fields[1:] {
		if f.arm == "default" {
			def = &f
			continue
		}
		cond := fmt.Sprintf("x.%s == %s", disc.name, f.arm)
		if f.since > 0 {
			cond += fmt.Sprintf(" && v >= %d", f.since)
		}
		fmt.Fprintf(b, "case %s:\n", cond)
		body(f)
	}
	b.WriteString("default:\n")
	if def != nil {
		body(*def)
	} else {
		fmt.Fprintf(b, "%s.NoArm(uint32(x.%s))\n", coder, disc.name)
	}
	b.WriteString("}\n")
}

// maxWire writes MaxWire's body: the most s encodes to at v, under its tags'
// maxima, each field and arm counted only where it is on the wire.
func (g *gen) maxWire(b *bytes.Buffer, s *strct) {
	fields, total, acc := s.fields, "n", "n += %s\n"
	if s.union {
		fields, total, acc = s.fields[1:], "arm", "arm = max(arm, %s)\n"
	}
	fixed := 0
	var lines []string
	for _, f := range fields {
		if f.t.kind == kVoid {
			continue
		}
		n, expr := g.size(f.t)
		switch {
		case f.since > 0:
			lines = append(lines, fmt.Sprintf("if v >= %d {\n"+acc+"}\n", f.since, g.sizeExpr(f.t)))
		case expr != "":
			lines = append(lines, fmt.Sprintf(acc, expr))
		case s.union:
			fixed = max(fixed, n)
		default:
			fixed += n
		}
	}
	head := 0
	if s.union {
		head = 4
	}
	if s.bitmap {
		fixed += 4 // attrlist4's length
	}
	if len(lines) == 0 {
		fmt.Fprintf(b, "return %d\n", head+fixed)
		return
	}
	fmt.Fprintf(b, "%s := %d\n%s", total, fixed, strings.Join(lines, ""))
	if s.union {
		b.WriteString("return 4 + arm\n")
	} else {
		b.WriteString("return n\n")
	}
}
