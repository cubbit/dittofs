package wire_test

import (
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
