// Command gen writes XDR's codec (RFC 4506) for the struct types declared in
// the Go files it is named, in one file beside them: DecodeWire, EncodeWire,
// MaxWire and IsZero, which RFC 20 section 4.7's Decoder and Encoder require,
// as ordinary Go over nfs/wire's runtime, so nothing is looked up while a
// request is served (RFC 20 section 5.1). go generate runs it from the
// package's directory:
//
//	//go:generate go run <dir>/nfs/wire/gen -o codec_gen.go read.go write.go
//
// With -types, it also writes a test file listing those structs, which the
// package's fuzz target round-trips, and a test that checks each one's IsZero,
// MaxWire and nil encoding (adaptertest/codectest).
//
// A field's Go type states its fixed form: uint32, uint64, int64, bool, or a
// type named over one (an enum); [N]byte, a fixed-length opaque; [N] of one of
// those, a fixed-length array; a struct declared beside it; *T of such a
// struct, optional data. Its xdr tag states the rest: max=N, the bound of a
// string, a []byte opaque or a []T array of integers, bools or structs, which
// each must carry; list, with max=N, on a []T of structs, an XDR linked list
// (RFC 4506 section 4.19) of at most N elements; union, on a union's discriminant, a uint32 and its struct's
// first field, every other field an arm tagged case=V or default, a void arm a
// blank field of type struct{}; since=N, a field or arm on the wire from minor
// version N on; bitmap, with max=N, on a [W]uint32, W at most N, a bitmap4 of
// at most N words held in W, a word past them read and dropped, and as many
// written as the highest one set; attr=N, on every field of a struct but its
// first, a bitmap, makes the struct fattr4 (RFC 8881 section 3.3.7): the first
// field its attrmask, each other the attribute of bit N, declared in bit
// order, held by value and present when its bit is set, its since the minor
// version it is served from, a bitmap attribute holding all N words; and one
// bool tagged unserved, on no wire. Such a struct also gets servedXDR, the
// bits it has a field for at a version. Where its decode meets any other bit,
// past W too, it sets that bool, clears the mask and reads no attribute, for
// the caller to refuse; its encode refuses such a value, and such a bit. A
// field it cannot honour fails generation, naming the field, and nothing is
// written.
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	out := flag.String("o", "", "the file to write, in the inputs' directory")
	types := flag.String("types", "", "a test file to write besides, listing every struct the codec is for")
	flag.Parse()
	if *out == "" || flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: gen -o codec_gen.go file.go...")
		os.Exit(2)
	}
	src, err := generate(".", flag.Args())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(*out, src, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *types == "" {
		return
	}
	if src, err = generateTypes(".", flag.Args()); err == nil {
		err = os.WriteFile(*types, src, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
