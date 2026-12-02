package rpcclient

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// TestACallIsRefusedPastOneRecord sends the largest call one record holds and
// one argument byte more: the first leaves as a record of MaxRecord bytes, the
// second is refused before a byte is written, where the record mark would
// otherwise panic.
func TestACallIsRefusedPastOneRecord(t *testing.T) {
	room := wire.MaxRecord - wire.NoneCallLen
	for _, tc := range []struct {
		args int
		sent bool
	}{{room, true}, {room + 1, false}} {
		client, server := net.Pipe()
		got := make(chan int, 1)
		go func() {
			rec, err := readRecord(server)
			if err != nil {
				got <- -1
			} else {
				got <- len(rec)
			}
			_ = server.Close()
		}()
		_, err := exchange(context.Background(), client, 10*time.Second, 1, 100003, 3, 0, make([]byte, tc.args))
		_ = client.Close()
		n := <-got
		if tc.sent && n != wire.MaxRecord {
			t.Errorf("a call of %d argument bytes: the peer read a record of %d bytes, want %d", tc.args, n, wire.MaxRecord)
		}
		if !tc.sent && (err == nil || n != -1) {
			t.Errorf("a call of %d argument bytes: err %v, peer read %d bytes, want a refusal and nothing sent", tc.args, err, n)
		}
	}
}
