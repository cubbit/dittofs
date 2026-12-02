package nsm

import (
	"bytes"
	"fmt"
	"reflect"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// knfsd's captured SM_NOTIFY decodes as the restarted host ditto0926 at state
// 7, every byte taken, and its reply carries no status, its result void (X/Open
// XNFS's status monitor): the procedure number and the argument agree with
// the capture and with the header codec.
func TestCapturedNotify(t *testing.T) {
	c, err := wire.ParseCall(golden(t, "knfsd-nfs3-nlm-nsm-notify-call"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Procedure() != wire.ProcNSMNotify {
		t.Fatalf("the captured SM_NOTIFY is procedure %d, want %d", c.Procedure(), wire.ProcNSMNotify)
	}
	var a statChge
	if n, err := a.DecodeWire(c.Args(), wire.VersNSM1); err != nil || n != len(c.Args()) {
		t.Fatalf("decode: %d of %d bytes, %v", n, len(c.Args()), err)
	}
	if !bytes.Equal(a.MonName, []byte("ditto0926")) || a.State != 7 {
		t.Errorf("decoded mon_name %q, state %d; want ditto0926, 7", a.MonName, a.State)
	}
	if n := wire.StatusLen(c); n != 0 {
		t.Errorf("SM_NOTIFY's reply head is %d bytes, want none", n)
	}
}

// stat_chge's mon_name tag, which cannot name a constant, is SM_MAXSTRLEN.
func TestMonNameTagIsSMMaxStrLen(t *testing.T) {
	f, _ := reflect.TypeFor[statChge]().FieldByName("MonName")
	if got := f.Tag.Get("xdr"); got != fmt.Sprintf("max=%d", smMaxStrLen) {
		t.Errorf("statChge.MonName tag = %q, want max=%d", got, smMaxStrLen)
	}
}
