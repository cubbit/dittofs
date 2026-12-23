// Package codectest checks what every codec nfs/wire/gen writes must hold,
// from the structs alone: their Go types and their xdr tags. The generator's
// -types file calls it, so a struct is checked from the run that adds it.
package codectest

import (
	"bytes"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// codec is what the generator writes for every struct.
type codec interface {
	EncodeWire(v uint32, out *resources.Buf) error
	MaxWire(v uint32) int
	IsZero() bool
}

const (
	xdrWord  = 4 // a uint32, a bool, a length or a count (RFC 4506 section 4)
	xdrHyper = 8 // a uint64 or an int64

	// versions is the versions checked, from 0: every NFSv4 minor version, and
	// both of the client record's.
	versions = 3

	// elements is the most a filled array holds. The rest of its maximum is
	// counted, not made: a READDIR reply's would take 2 GiB.
	elements = 2
)

// Codecs checks each of types, a pointer to a zero struct the generator wrote
// a codec for, at every version:
//
//   - the zero value IsZero, and is not with any one exported field set;
//   - a nil pointer encodes as the zero value does;
//   - the zero value encodes to at most MaxWire bytes, and the largest value
//     the tags admit to exactly MaxWire: fewer would grow a reply past the
//     buffer sized for it, more would hold memory no reply can use.
func Codecs(t *testing.T, types []any) {
	if len(types) == 0 {
		t.Fatal("no struct to check")
	}
	for _, c := range types {
		typ := reflect.TypeOf(c).Elem()
		if !fresh(typ).IsZero() {
			t.Errorf("a zero %s is not zero", typ)
		}
		filler{t, versions - 1}.fields(typ)
		for v := range uint32(versions) {
			f := filler{t, v}
			f.empty(typ)
			x := reflect.New(typ).Elem()
			past := f.fill(x, tags{})
			if got, want := f.size(x)+past, fresh(typ).MaxWire(v); got != want {
				t.Errorf("%s at %d: its largest value encodes to %d bytes, MaxWire is %d", typ, v, got, want)
			}
		}
	}
}

func fresh(typ reflect.Type) codec { return reflect.New(typ).Interface().(codec) }

// filler fills values for one version.
type filler struct {
	t *testing.T
	v uint32
}

// fields checks IsZero with each exported field of typ set alone.
func (f filler) fields(typ reflect.Type) {
	for i := range typ.NumField() {
		sf := typ.Field(i)
		if !sf.IsExported() || sf.Type.Kind() == reflect.Struct && sf.Type.NumField() == 0 {
			continue // a void one holds nothing to set
		}
		x := reflect.New(typ)
		f.fill(x.Elem().Field(i), read(sf))
		if x.Interface().(codec).IsZero() {
			f.t.Errorf("%s with %s set is zero", typ, sf.Name)
		}
	}
}

// empty checks a zero typ's bytes, and a nil one's. A union with no arm for 0
// refuses both.
func (f filler) empty(typ reflect.Type) {
	zero, zeroErr := encode(fresh(typ), f.v)
	null, nullErr := encode(reflect.Zero(reflect.PointerTo(typ)).Interface().(codec), f.v)
	if (zeroErr == nil) != (nullErr == nil) || !bytes.Equal(zero, null) {
		f.t.Errorf("%s at %d: nil encodes to %x, %v; want the zero value's %x, %v", typ, f.v, null, nullErr, zero, zeroErr)
	}
	if most := fresh(typ).MaxWire(f.v); len(zero) > most {
		f.t.Errorf("%s at %d: the zero value encodes to %d bytes, past MaxWire's %d", typ, f.v, len(zero), most)
	}
}

func encode(c codec, v uint32) ([]byte, error) {
	var out resources.Buf
	err := c.EncodeWire(v, &out)
	return bytes.Join(out.AppendBuffers(nil), nil), err
}

// size is the bytes x, a struct, encodes to.
func (f filler) size(x reflect.Value) int {
	b, err := encode(x.Addr().Interface().(codec), f.v)
	if err != nil {
		f.t.Errorf("%s at %d: its largest value does not encode: %v", x.Type(), f.v, err)
	}
	return len(b)
}

// tags is a field's xdr tag, as the generator's command documents it.
type tags struct {
	max, since  int
	list, union bool
	arm         string // a case's value or "default"
	attr        int    // -1 for none
}

func read(sf reflect.StructField) tags {
	g := tags{attr: -1}
	for opt := range strings.SplitSeq(sf.Tag.Get("xdr"), ",") {
		key, val, _ := strings.Cut(opt, "=")
		n, _ := strconv.Atoi(val)
		switch key {
		case "max":
			g.max = n
		case "since":
			g.since = n
		case "list":
			g.list = true
		case "union":
			g.union = true
		case "case":
			g.arm = val
		case "default":
			g.arm = key
		case "attr":
			g.attr = n
		}
	}
	return g
}

// fill sets x to the largest value its tags admit, and returns the bytes its
// arrays' elements past the ones made would encode to.
func (f filler) fill(x reflect.Value, g tags) (past int) {
	switch x.Kind() {
	case reflect.Bool:
		x.SetBool(true)
	case reflect.Uint8, reflect.Uint32, reflect.Uint64:
		x.SetUint(1<<x.Type().Bits() - 1)
	case reflect.Int64:
		x.SetInt(-1)
	case reflect.String:
		x.SetString(strings.Repeat("x", g.max))
	case reflect.Array:
		for i := range x.Len() {
			f.fill(x.Index(i), tags{})
		}
	case reflect.Slice:
		return f.slice(x, g)
	case reflect.Pointer:
		if x.Type() == reflect.TypeFor[*resources.Buf]() {
			x.Set(reflect.ValueOf(&resources.Buf{B: make([]byte, g.max)}))
			return 0
		}
		x.Set(reflect.New(x.Type().Elem()))
		return f.fill(x.Elem(), tags{})
	case reflect.Struct:
		return f.structure(x)
	default:
		f.t.Fatalf("no value to fill a %s with", x.Type())
	}
	return 0
}

func (f filler) slice(x reflect.Value, g tags) (past int) {
	elem := x.Type().Elem()
	if elem.Kind() == reflect.Uint8 {
		x.SetBytes(make([]byte, g.max))
		return 0
	}
	one := reflect.New(elem).Elem()
	past = f.fill(one, tags{})
	size := past
	switch elem.Kind() {
	case reflect.Struct:
		size += f.size(one)
	case reflect.Uint64, reflect.Int64:
		size += xdrHyper
	default:
		size += xdrWord
	}
	if g.list {
		size += xdrWord // the flag before each element
	}
	made := min(g.max, elements)
	x.Set(reflect.MakeSlice(x.Type(), made, made))
	for i := range made {
		x.Index(i).Set(one)
	}
	return made*past + (g.max-made)*size
}

// structure fills x's fields on the wire at the version: every one, but a
// union's, of which it keeps the arm that encodes longest, the last of equal
// ones, so that a union of void arms is not left at 0, its zero value.
func (f filler) structure(x reflect.Value) (past int) {
	typ := x.Type()
	mask := map[int]uint32{} // the attributes' bits, by word
	longest := -1
	for i := range typ.NumField() {
		sf := typ.Field(i)
		g := read(sf)
		switch {
		case uint32(g.since) > f.v || g.union || !sf.IsExported() && g.arm == "":
			continue
		case g.arm != "":
			arm := reflect.New(typ).Elem()
			armPast := 0
			disc := arm.Field(0)
			f.fill(disc, tags{}) // the default's: a value no case names
			if n, err := strconv.ParseUint(g.arm, 0, disc.Type().Bits()); err == nil {
				disc.SetUint(n)
			}
			if sf.IsExported() {
				armPast = f.fill(arm.Field(i), g)
			}
			if n := f.size(arm) + armPast; n >= longest {
				longest, past = n, armPast
				x.Set(arm)
			}
			continue
		case g.attr >= 0:
			mask[g.attr/32] |= 1 << (g.attr % 32)
		}
		past += f.fill(x.Field(i), g)
	}
	if len(mask) == 0 {
		return past
	}
	// The mask names the attributes filled, and MaxWire counts its words with
	// none, which the encoder drops after the last with one.
	words := x.Field(0)
	last := 0
	for w := range words.Len() {
		words.Index(w).SetUint(uint64(mask[w]))
		if mask[w] != 0 {
			last = w + 1
		}
	}
	return past + (words.Len()-last)*xdrWord
}
