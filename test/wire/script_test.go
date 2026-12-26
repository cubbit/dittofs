package wire

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
)

// A script is a list of requests, sent in this order to each server.
type script struct {
	name  string
	steps []send
}

// catalogue is every script.
var catalogue = []script{negotiate()}

// A send is a step of a script, with its request and what the reference server does with it.
//
// decision: a request is a plain struct written by encoding/binary, with no codec of the adapter's:
// a script that shares one with the server it checks can't see what both have wrong. Withdraw it
// for a codec that nothing of the server's uses.
type send struct {
	step
	message func(id uint64) []byte
	// answer is the status of the reference's reply, as tshark shows it, or closed or inSMB1.
	answer string
}

// success is the answer to a request that is granted.
const success = "STATUS_SUCCESS (0x00000000)"

// apart gives each of sends a connection of its own, beginning with the first'th of the script.
func apart(first int, sends ...send) []send {
	for i := range sends {
		sends[i].conn = first + i
	}

	return sends
}

// encode is vs one after the other, as they are on the wire.
func encode(vs ...any) []byte {
	var b bytes.Buffer
	for _, v := range vs {
		// Only a value of no fixed size is refused, and TestScripts writes each message.
		if err := binary.Write(&b, binary.LittleEndian, v); err != nil {
			panic(err)
		}
	}

	return b.Bytes()
}

// request is an SMB2 request of command cmd with body, that asks for a credit.
func request(id uint64, cmd uint16, body []byte) []byte {
	return smbclient.Encode(smbclient.Request{Command: cmd, Credits: 1, ID: id, Body: body})
}

// A step is known by its name, and a connection by its place among those the script opens. Catches
// two steps under one name, whose differences would be told as one's, and a connection numbered
// out of its turn, whose messages would be taken for another's.
func TestScripts(t *testing.T) {
	names := map[string]bool{}

	for _, s := range catalogue {
		if names[s.name] {
			t.Errorf("two scripts are called %s", s.name)
		}

		names[s.name] = true
		steps, conns := map[string]bool{}, 0

		for _, p := range s.steps {
			if steps[p.name] || p.name == "" || strings.ContainsAny(p.name, "/#") {
				t.Errorf("%s: the step's name %q is taken, or is none", s.name, p.name)
			}

			steps[p.name] = true

			if p.conn > conns {
				t.Errorf("%s: %s is on connection %d before there is a connection %d", s.name, p.name, p.conn, conns)
			}

			conns = max(conns, p.conn+1)

			if len(p.message(0)) == 0 || p.answer == "" {
				t.Errorf("%s: %s sends nothing, or has no answer", s.name, p.name)
			}
		}
	}
}
