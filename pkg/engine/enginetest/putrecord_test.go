package enginetest

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// PutRecord plants a record over a key the store holds and over one it does
// not; each restore puts back what the key held, or no key, and a second
// restore changes nothing written since.
func TestPutRecordRestoresWhatTheKeyHeld(t *testing.T) {
	f := New(t)
	present, absent := []byte("enginetest-putrecord-present"), []byte("enginetest-putrecord-absent")
	original, planted, later := []byte("original"), []byte{0xff}, []byte("later")

	set := func(key, value []byte) {
		t.Helper()
		if err := f.kv.Update(t.Context(), func(tx kv.Txn) error { return tx.Set(key, value) }); err != nil {
			t.Fatalf("set %q: %v", key, err)
		}
	}
	get := func(key []byte) ([]byte, bool) {
		t.Helper()
		var v []byte
		err := f.kv.View(t.Context(), func(r kv.Reader) error {
			got, err := r.Get(key)
			v = bytes.Clone(got)
			return err
		})
		if errors.Is(err, kv.ErrNotFound) {
			return nil, false
		}
		if err != nil {
			t.Fatalf("get %q: %v", key, err)
		}
		return v, true
	}
	set(present, original)

	for _, tc := range []struct {
		name string
		key  []byte
		want []byte // nil: no key
	}{
		{"a present key", present, original},
		{"an absent key", absent, nil},
	} {
		restore := f.PutRecord(tc.key, planted)
		if got, ok := get(tc.key); !ok || !bytes.Equal(got, planted) {
			t.Errorf("%s: after PutRecord the store holds %q (present %v), want %q", tc.name, got, ok, planted)
		}

		restore()
		switch got, ok := get(tc.key); {
		case tc.want == nil && ok:
			t.Errorf("%s: after restore the store holds %q, want no key", tc.name, got)
		case tc.want != nil && (!ok || !bytes.Equal(got, tc.want)):
			t.Errorf("%s: after restore the store holds %q (present %v), want %q", tc.name, got, ok, tc.want)
		}

		set(tc.key, later)
		restore()
		if got, ok := get(tc.key); !ok || !bytes.Equal(got, later) {
			t.Errorf("%s: a second restore left %q (present %v), want %q written after the first", tc.name, got, ok, later)
		}
	}
}
