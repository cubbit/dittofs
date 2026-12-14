//go:build linux

package fuzz

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func TestCompareReadlink(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	s := Step{Op: "readlink", Args: map[string]string{"path": "f1"}}
	d, _ := c.compare(s, Reply{Out: &Output{Bytes: []byte("f0")}}, Reply{Out: &Output{Bytes: []byte("f2")}})
	if d == nil || d.Sig != "readlink:target" || d.Ref != `"f0"` || d.Dut != `"f2"` {
		t.Fatalf("got %+v", d)
	}
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: []byte("f0")}}, Reply{Out: &Output{Bytes: []byte("f0")}}); d != nil {
		t.Fatalf("equal targets: got %+v", d)
	}
}

func TestGetbtimeAllOnesIsNotZero(t *testing.T) {
	all := bytes.Repeat([]byte{0xFF}, 8)
	zero := make([]byte, 8)
	tick := func(v uint64) []byte {
		b := make([]byte, 8)
		binary.LittleEndian.PutUint64(b, v)
		return b
	}
	s := Step{Op: "getbtime", Args: map[string]string{"path": "f0"}}

	for _, tc := range []struct {
		name     string
		ref, dut []byte
		sig      string
	}{
		{"valid ref, invalid dut", zero, all, "getbtime:ftbtime:invalid:dut"},
		{"invalid ref, valid dut", all, zero, "getbtime:ftbtime:invalid:ref"},
		{"two different invalid values", all, tick(math.MaxInt64 + 1), "getbtime:ftbtime:invalid:both"},
	} {
		c := newComparer("smb", "sd", testResolver())
		if d, _ := c.compare(s, Reply{Out: &Output{Bytes: tc.ref}}, Reply{Out: &Output{Bytes: tc.dut}}); d == nil || d.Sig != tc.sig {
			t.Errorf("%s: got %+v, want %s", tc.name, d, tc.sig)
		}
	}

	c := newComparer("smb", "sd", testResolver())
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: all}}, Reply{Out: &Output{Bytes: all}}); d != nil {
		t.Fatalf("all-ones vs all-ones: got %+v, want agreement", d)
	}

	c = newComparer("smb", "sd", testResolver())
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: tick(0)}}, Reply{Out: &Output{Bytes: tick(5_000_000)}}); d != nil {
		t.Fatalf("valid values within the first-look slack: got %+v, want agreement", d)
	}

	c = newComparer("smb", "sd", testResolver())
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: tick(math.MaxInt64)}}, Reply{Out: &Output{Bytes: tick(math.MaxInt64)}}); d != nil {
		t.Fatalf("largest valid FILETIME: got %+v, want agreement", d)
	}
}
