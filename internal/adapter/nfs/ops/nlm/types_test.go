package nlm

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Every bounded field of NLM's argument and result types spells its XNFS
// bound in a struct tag, which cannot name a constant: each tag is the
// constant its field's XDR type takes.
func TestTagBoundsAreXNFS(t *testing.T) {
	want := map[string]int{
		"CallerName": lmMaxStrLen,
		"Name":       lmMaxNameLen,
		"Cookie":     maxNetobjSz,
		"FH":         maxNetobjSz,
		"OH":         maxNetobjSz,
	}
	types := []reflect.Type{
		reflect.TypeFor[nlm4Lock](),
		reflect.TypeFor[nlm4Share](),
		reflect.TypeFor[nlm4Holder](),
		reflect.TypeFor[nlm4TestArgs](),
		reflect.TypeFor[nlm4LockArgs](),
		reflect.TypeFor[nlm4CancArgs](),
		reflect.TypeFor[nlm4UnlockArgs](),
		reflect.TypeFor[nlm4ShareArgs](),
		reflect.TypeFor[nlm4Notify](),
		reflect.TypeFor[nlm4TestRes](),
		reflect.TypeFor[nlm4Res](),
	}
	checked := 0
	for _, typ := range types {
		for f := range typ.Fields() {
			if f.Type.Kind() != reflect.Slice {
				continue
			}
			n, ok := want[f.Name]
			if !ok {
				t.Errorf("%s.%s is a variable-length field with no bound in the table", typ.Name(), f.Name)
				continue
			}
			if got := f.Tag.Get("xdr"); got != fmt.Sprintf("max=%d", n) {
				t.Errorf("%s.%s tag = %q, want max=%d", typ.Name(), f.Name, got, n)
			}
			checked++
		}
	}
	if checked != 15 {
		t.Errorf("checked %d bounded fields, want the 15 types.go declares", checked)
	}
}

// The widths the translations hold as constants are the generated codec's:
// an owner's svid and an NLM host's Boot.
func TestWidthsAreTheCodecs(t *testing.T) {
	if svid := (*ownerSvid)(nil).MaxWire(wire.VersNLM4); maxOH != wire.MaxClientName-svid {
		t.Errorf("maxOH = %d, want MaxClientName %d less ownerSvid's %d", maxOH, wire.MaxClientName, svid)
	}
	if got, want := (*bootState)(nil).MaxWire(wire.VersNLM4), len(vfs.ClientInfo{}.Boot); got != want {
		t.Errorf("bootState.MaxWire = %d, want vfs.ClientInfo.Boot's %d", got, want)
	}
}
