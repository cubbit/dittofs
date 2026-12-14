package identity

import (
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/secrets"
)

// A State whose machine inputs equal the one it replaces takes that State's
// ring rather than deriving the keys again, and one with a changed version
// derives its own.
func TestMachineRingReusedWhenUnchanged(t *testing.T) {
	joined := func(password string) State {
		st := State{
			Directory: &directory.Record{Realm: "CORP.EXAMPLE"},
			Machine:   []secrets.Version{{Number: 1, Value: []byte(password), Meta: secrets.Meta{KeyVersion: 1}}},
			Join:      entity.MachineJoin{Joined: true, Account: "NAS$", Names: []string{"cifs/nas.corp.example"}},
		}
		st.Join.LastRotation.Version = 1
		st.Join.LastRotation.Confirmed = time.Date(2031, 3, 4, 12, 0, 0, 0, time.UTC)
		return st
	}
	log := slog.New(slog.DiscardHandler)
	prev := joined("pw1")
	prev.machine = buildMachineRing(&prev, nil, log)
	if len(prev.machine.keys) == 0 {
		t.Fatal("the first State derived no keys")
	}
	same := joined("pw1")
	if got := buildMachineRing(&same, &prev, log); reflect.ValueOf(got.keys).Pointer() != reflect.ValueOf(prev.machine.keys).Pointer() {
		t.Error("an unchanged State derived its keys again, want the ring of the State it replaces")
	}
	changed := joined("pw2")
	if got := buildMachineRing(&changed, &prev, log); reflect.ValueOf(got.keys).Pointer() == reflect.ValueOf(prev.machine.keys).Pointer() {
		t.Error("a State with a changed password kept the ring of the State it replaces")
	}
}
