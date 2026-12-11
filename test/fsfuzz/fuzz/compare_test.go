//go:build linux

package fuzz

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestGetbtimeAllOnesIsNotZero(t *testing.T) {
	all := bytes.Repeat([]byte{0xFF}, 8)
	zero := make([]byte, 8)
	tick := func(v uint64) []byte {
		b := make([]byte, 8)
		binary.LittleEndian.PutUint64(b, v)
		return b
	}
	s := Step{Op: "getbtime", Args: map[string]string{"path": "f0"}}

	c := newComparer("sd", testResolver())
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: zero}}, Reply{Out: &Output{Bytes: all}}); d == nil || d.Sig != "getbtime:ftbtime:invalid" {
		t.Fatalf("all-ones vs zero: got %+v, want getbtime:ftbtime:invalid", d)
	}

	c = newComparer("sd", testResolver())
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: all}}, Reply{Out: &Output{Bytes: all}}); d != nil {
		t.Fatalf("all-ones vs all-ones: got %+v, want agreement", d)
	}

	c = newComparer("sd", testResolver())
	if d, _ := c.compare(s, Reply{Out: &Output{Bytes: tick(0)}}, Reply{Out: &Output{Bytes: tick(5_000_000)}}); d != nil {
		t.Fatalf("valid values within the first-look slack: got %+v, want agreement", d)
	}
}
