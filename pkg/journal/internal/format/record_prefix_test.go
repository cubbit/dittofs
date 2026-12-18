package format

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// TestAppendRecordPrefixMatchesAppendRecord pins the split encoding to
// AppendRecord's: prefix, payload and padding written in order are its
// record byte for byte, for writes and fills of every padding remainder,
// appended to an empty dst and to one already holding bytes, whose length
// the padding must not count.
func TestAppendRecordPrefixMatchesAppendRecord(t *testing.T) {
	const maxPayload = 17 // two padding grids and one byte over
	held := []byte("held")
	for _, kind := range []Kind{KindWrite, KindFill} {
		for n := range int64(maxPayload + 1) {
			for _, dst := range [][]byte{nil, held} {
				h := RecordHeader{
					Kind:          kind,
					Segment:       testSegment,
					File:          testRecordFile,
					Seq:           testRecordSeq,
					Version:       testRecordVersion,
					Tag:           testRecordTag,
					SyncedThrough: testRecordSyncedThrough,
					Offset:        64,
					Extent:        core.Extent{Off: testRecordFileOffset, Len: n},
				}
				body := RecordBody{Payload: scanPayload(int(n))}
				if kind == KindWrite {
					body.MTime = testWriteMTime
				}
				want := AppendRecord(nil, testIdentity, h, body)
				prefix, tail := AppendRecordPrefix(bytes.Clone(dst), nil, testIdentity, h, body)
				if !bytes.HasPrefix(prefix, dst) {
					t.Fatalf("kind %d, %d payload bytes: prefix = %x, want it to keep dst %x", kind, n, prefix, dst)
				}
				got := append(append(bytes.Clone(prefix[len(dst):]), body.Payload...), tail...)
				if !bytes.Equal(got, want) {
					t.Errorf("kind %d, %d payload bytes, %d bytes in dst: split record = %x, want %x", kind, n, len(dst), got, want)
				}
			}
		}
	}
}

// TestAppendRecordPrefixRefuses pins the panics: a kind with no payload, and
// a record AppendRecord itself refuses.
func TestAppendRecordPrefixRefuses(t *testing.T) {
	for _, c := range []struct {
		name string
		h    RecordHeader
		body RecordBody
		want string
	}{
		{"a truncate", wantRecordAt(t, "truncate").h, RecordBody{}, "carries no payload"},
		{"a write whose payload is not its length", RecordHeader{
			Kind:    KindWrite,
			File:    testRecordFile,
			Version: testRecordVersion,
			Extent:  core.Extent{Len: 2},
		}, RecordBody{Payload: []byte{1}}, "want the length 2"},
	} {
		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Errorf("%s: AppendRecordPrefix returned; want a panic matching %q", c.name, c.want)
					return
				}
				if got := fmt.Sprint(r); !strings.Contains(got, c.want) {
					t.Errorf("%s: AppendRecordPrefix panicked with %q, want it to mention %q", c.name, got, c.want)
				}
			}()
			AppendRecordPrefix(nil, nil, testIdentity, c.h, c.body)
		}()
	}
}
