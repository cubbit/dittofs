// Command gen writes SMB2's codec (MS-SMB2 2.2) for the struct types declared
// in the Go files it is named, in one file beside them: DecodeWire,
// EncodeWire, MaxWire and IsZero, which RFC 20 section 4.7's Decoder and
// Encoder require, as ordinary Go over smb/wire's runtime, so nothing is
// looked up while a request is served (RFC 20 section 5.1). go generate runs
// it from the package's directory:
//
//	//go:generate go run <dir>/smb/wire/gen -o codec_gen.go create.go
//
// A field's Go type states a fixed field: uint8, uint16, uint32, uint64 or a
// type named over one; [N]byte; a blank (_) for a Reserved field. Its smb2 tag
// states the rest, in MS-SMB2's field order:
//
//   - size=N on a blank uint16: a StructureSize, refused unless N; an N past
//     the fixed part counts the variable part's start, its first byte for an
//     odd N, refused when missing and written when the variable part is
//     empty, but where empty says that part may be empty, as a reply's may;
//   - name=L on a blank uint8, uint16 or uint32: a layout field, an offset, length or
//     count the encoder fills from the field it describes;
//   - offset=L, len=L, count=L: where a variable field lies and how long it
//     is, in bytes or members; with no offset it follows the field before;
//   - max=N: the most a length or count may be, which every variable field
//     carries;
//   - align=N on a field with an offset: the multiple its offset must be;
//   - utf16 on a string: UTF-16LE;
//   - nul on a []byte that follows the field before it: a null after it, which
//     its length does not count (an extended attribute's name);
//   - chain on a []T with offset, count and an align that is a multiple of
//     8, as the decoder asks the offset be: each member at the next multiple
//     of 8 (negotiate contexts), and with no offset the first right after a
//     fixed part of a multiple of 8 bytes (LOCK's elements); chain=L on a []T
//     with offset and len: each found from the one before by its first field,
//     a blank uint32 named L (create contexts); chain=L alone, with max and align: the same, filling
//     the rest of the structure, so its last field (MS-FSCC 2.4's lists). A
//     linked chain's align, 4 or 8, is each member's, and with pad the last is
//     padded to it too (notification entries), and with most=N a chain of more
//     than N members is refused as it is decoded, before any is;
//   - union on a []byte or integer discriminant, case=V on each arm, a struct
//     whose bytes the discriminant's value V chooses, and default on one
//     []byte arm, the bytes of any other, kept up to its max and none past
//     it: the arms share one offset and len, bounded by the bytes holding
//     them alone; known=V|V on the default, the values the server knows with
//     no arm of their own, whose bytes past its max refuse the message;
//   - exact on an arm: its data is refused unless its struct takes every byte
//     of it (MS-SMB2 3.3.5.9's create contexts);
//   - since=D: on the wire from dialect D on, one RFC 22 serves, written as
//     hex: 0x210, 0x300, 0x302 or 0x311;
//   - if=L:V on a chain: on the wire only when L, a []uint16 field before it,
//     holds V (a NEGOTIATE request's negotiate contexts, there when its
//     Dialects hold 0x0311).
//
// An empty tag states nothing but that its struct, of plain fixed fields alone,
// is a wire struct: one with no tag at all gains no codec.
//
// []byte, string, []uint16 (with count), []T, an arm T and a *resources.Buf, the
// bytes a structure lends last, take tags; a field the generator cannot honour
// fails generation, naming the field, and nothing is written.
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	out := flag.String("o", "", "the file to write, in the inputs' directory")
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
}
