package nfswire

import (
	"slices"
	"testing"
)

// TestMissingLabelsMatchesWhole holds the label check to whole labels in
// any element of a path: LOOKUP (3), NFSv3's, is not NFSv4's LOOKUP (15),
// and a label sitting above other elements counts.
func TestMissingLabelsMatchesWhole(t *testing.T) {
	skel := []byte("# TShark (Wireshark) 4.6.4\n" +
		"nfs/nfs.ops.count/nfs.opcode=LOOKUP (15)/nfs.status=OK (0)\n" +
		"nfs/nfs.procedure_v3=GETATTR (1)\n")
	for _, tc := range []struct {
		want, missing []string
	}{
		{[]string{"LOOKUP (15)", "OK (0)", "GETATTR (1)"}, nil},
		{[]string{"LOOKUP (3)"}, []string{"LOOKUP (3)"}},
		{[]string{"LOOKUP"}, []string{"LOOKUP"}},
		{[]string{"4.6.4"}, []string{"4.6.4"}},
	} {
		if got := missingLabels(skel, tc.want); !slices.Equal(got, tc.missing) {
			t.Errorf("missingLabels(%q) = %q, want %q", tc.want, got, tc.missing)
		}
	}
}
