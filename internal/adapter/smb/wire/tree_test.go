package wire_test

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// The codec's bound of a path is the named one.
func TestTheTreePathsMaximum(t *testing.T) {
	path, ok := reflect.TypeFor[wire.TreeConnect]().FieldByName("Path")
	want := fmt.Sprintf("max=%d", wire.MaxTreePath)
	if !ok || !slices.Contains(strings.Split(path.Tag.Get("smb2"), ","), want) {
		t.Errorf("TreeConnect.Path tag = %q, want %s", path.Tag.Get("smb2"), want)
	}
}

// A TREE_CONNECT cut short anywhere is refused, where its extension is looked
// for too, and nothing past the message is read.
func TestATreeConnectCutShortIsRefused(t *testing.T) {
	whole := golden(t, "samba-tree-treeconnect-request")
	for n := range whole {
		b := bytes.Clone(whole[:n])[:n:n] // its own array, so a read past n panics
		if _, err := new(wire.TreeConnectRequest).DecodeWire(b, wire.Dialect311); err == nil {
			t.Errorf("the first %d of %d bytes decode", n, len(whole))
		}
	}
}
