package sid

import (
	"bytes"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// Each shared vector's bytes and string are one SID, both ways. The adapters'
// translation holds its own SID codec to the same file, since it may not
// import this package, so the two spell every SID there alike.
func TestSharedVectors(t *testing.T) {
	data, err := os.ReadFile("../../../internal/adapter/translate/testdata/sids.txt")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for line := range strings.Lines(string(data)) {
		text, digits, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || text == "#" {
			continue
		}
		n++
		raw, err := hex.DecodeString(digits)
		if err != nil {
			t.Fatalf("%s: %v", text, err)
		}
		s, used, err := DecodeSID(raw)
		if err != nil || used != len(raw) || FormatSID(s) != text {
			t.Errorf("DecodeSID(%x) = %v, %d bytes, %v; want %s of %d bytes", raw, s, used, err, text, len(raw))
		}
		s, err = ParseSIDString(text)
		if err != nil {
			t.Errorf("ParseSIDString(%s): %v", text, err)
			continue
		}
		var b bytes.Buffer
		if EncodeSID(&b, s); !bytes.Equal(b.Bytes(), raw) {
			t.Errorf("EncodeSID(%s) = %x, want %x", text, b.Bytes(), raw)
		}
	}
	if n == 0 {
		t.Fatal("no SID in the shared vectors")
	}
}
